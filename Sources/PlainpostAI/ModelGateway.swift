import Foundation
import PlainpostCore

// The model gateway (docs/plans/2026-11-19-agent-actions-design.md, §5.2): every model call,
// remote or on the device, asks `route` first, so provider policy decides in one place, and
// `record`s what it used afterwards. Usage records stay on this device (owner decision O3 A):
// BYOK usage is never sent anywhere.

/// What a model call is for.
public enum ModelFeature: String, Codable, Sendable, CaseIterable {
    case askMail
    case smartInbox
    case summary
    case translate
    case autoDraft
    case writingStyle
    case embed
    /// A reply the person asked the AI to draft for a conversation.
    case draftReply
    /// Help with text being written: rewrite, adjust, translate in the composer, the onboarding demo.
    case writingHelp
    /// Free-form generation whose caller doesn't name its feature (a fallback: callers should).
    case generate
    /// A reply in a JSON schema (`generateStructured`), whose caller doesn't name its feature (a fallback).
    case structured
    /// Settings' one-word check of a key and model.
    case connectionCheck

    /// Who the call is made for, unless its caller says otherwise: Ask Mail is the agent,
    /// background work is the app itself.
    var defaultActor: ModelCallActor {
        switch self {
        case .askMail: .agent
        case .smartInbox, .autoDraft, .writingStyle, .embed: .system
        case .summary, .translate, .draftReply, .writingHelp, .generate, .structured, .connectionCheck: .person
        }
    }

    /// How soon the answer is needed, unless the caller says otherwise.
    var defaultPriority: ModelPriority {
        switch self {
        case .autoDraft, .writingStyle, .embed: .bulk
        case .smartInbox: .direct
        default: .interactive
        }
    }
}

/// What a caller tells the model call about itself: which feature it serves, and the account
/// and agent run it belongs to, where known. Every field is optional; the gateway's record
/// carries what is given.
public struct ModelCallContext: Codable, Sendable, Equatable {
    public var feature: ModelFeature?
    public var accountID: AccountID?
    /// The agent run (an Ask Mail turn) or job the call belongs to.
    public var runID: String?

    public init(feature: ModelFeature? = nil, accountID: AccountID? = nil, runID: String? = nil) {
        self.feature = feature
        self.accountID = accountID
        self.runID = runID
    }

    public static let none = ModelCallContext()

    /// The context of the work in progress: an agent turn sets it so every model request it
    /// makes (the model's own, and any provider call under a tool) carries the turn's run ID
    /// and account, without each layer passing them down. A request's own context wins.
    @TaskLocal public static var current = ModelCallContext()
}

/// What a call's prompt carries, for provider policy.
public enum ModelDataClass: String, Codable, Sendable, CaseIterable {
    /// Any part of a message: bodies, subjects, senders.
    case mailContent
    /// Only what the person typed.
    case userText
    /// Nothing personal (a connection check).
    case none
}

/// How soon the answer is needed (the 2026-07-12 preemption spec's scheduling classes).
public enum ModelPriority: String, Codable, Sendable, CaseIterable {
    /// Someone is waiting on screen.
    case interactive
    /// Asked for directly, but nobody watches it arrive.
    case direct
    /// Background work over many messages.
    case bulk
}

/// Who a call is made for. A stand-in until the actor shape of issue #24 exists: replace it
/// with that type, keeping the kinds.
public struct ModelCallActor: Codable, Sendable, Equatable, Hashable {
    public enum Kind: String, Codable, Sendable, CaseIterable {
        /// The person using the app, directly.
        case person
        /// Ask Mail, acting for the person.
        case agent
        /// The app on its own (Smart Inbox sorting, background work).
        case system
    }

    public var kind: Kind

    public init(kind: Kind) { self.kind = kind }

    public static let person = ModelCallActor(kind: .person)
    public static let agent = ModelCallActor(kind: .agent)
    public static let system = ModelCallActor(kind: .system)
}

/// One model call, as the gateway sees it before it is made.
public struct ModelCall: Sendable, Equatable {
    public var feature: ModelFeature
    public var dataClass: ModelDataClass
    public var actor: ModelCallActor
    public var accountID: AccountID?
    public var priority: ModelPriority
    /// The agent run or job the call belongs to, when there is one.
    public var runID: String?

    public init(
        feature: ModelFeature,
        dataClass: ModelDataClass,
        actor: ModelCallActor,
        accountID: AccountID? = nil,
        priority: ModelPriority,
        runID: String? = nil
    ) {
        self.feature = feature
        self.dataClass = dataClass
        self.actor = actor
        self.accountID = accountID
        self.priority = priority
        self.runID = runID
    }

    /// An Ask Mail model request: the agent reads mail for the person, who is waiting.
    public static let askMail = ModelCall(feature: .askMail, dataClass: .mailContent, actor: .agent, priority: .interactive)

    /// A call for `feature` that may carry mail, with the actor and priority the feature usually has.
    public static func mailContent(_ feature: ModelFeature, priority: ModelPriority? = nil) -> ModelCall {
        ModelCall(feature: feature, dataClass: .mailContent, actor: feature.defaultActor,
                  priority: priority ?? feature.defaultPriority)
    }

    /// The call with `context` filled in: its feature when it names one, and its account and
    /// run where the call has none.
    public func applying(_ context: ModelCallContext) -> ModelCall {
        var call = self
        if let feature = context.feature {
            call.feature = feature
            call.actor = feature.defaultActor
            call.priority = feature.defaultPriority
        }
        if call.accountID == nil { call.accountID = context.accountID }
        if call.runID == nil { call.runID = context.runID }
        return call
    }
}

/// The provider a call would go to.
public struct ModelProviderRef: Sendable, Equatable {
    /// The provider ID ("anthropic", "openai", "openrouter", "foundation", …).
    public var id: String
    /// Whether the model runs on this device, so nothing leaves it.
    public var runsLocally: Bool

    public init(id: String, runsLocally: Bool) {
        self.id = id
        self.runsLocally = runsLocally
    }

    /// A vendor the user connected with their own key.
    public static func remote(_ vendor: RemoteAIVendor) -> ModelProviderRef {
        ModelProviderRef(id: vendor.providerID, runsLocally: false)
    }

    /// Apple's on-device model.
    public static let foundation = ModelProviderRef(id: "foundation", runsLocally: true)
}

/// Who pays for a call.
public enum ModelBilling: String, Codable, Sendable {
    /// The user's own key with the vendor.
    case byok
    /// A Plainpost-provided model through the Central proxy (not built yet).
    case plainpost
    /// The on-device model: nobody is billed.
    case onDevice
}

/// Where an allowed call goes.
public struct ModelRoute: Sendable, Equatable {
    public var provider: ModelProviderRef
    /// The vendor for a remote call; nil on the device.
    public var vendor: RemoteAIVendor?
    /// The URL a remote request is sent to; nil on the device.
    public var endpoint: URL?
    public var billing: ModelBilling

    public init(provider: ModelProviderRef, vendor: RemoteAIVendor?, endpoint: URL?, billing: ModelBilling) {
        self.provider = provider
        self.vendor = vendor
        self.endpoint = endpoint
        self.billing = billing
    }
}

/// A call the gateway won't route.
public struct ModelRouteRefusal: Error, Equatable, Sendable {
    public enum Reason: String, Codable, Sendable, CaseIterable {
        /// The policy doesn't allow this provider at all.
        case providerNotAllowed
        /// The call carries mail and the policy doesn't let this provider read mail.
        case mailContentNotAllowed
        /// Only Plainpost-provided (or on-device) models are allowed.
        case plainpostOnly
        /// The gateway has no way to reach this provider (the Plainpost proxy, until it exists).
        case providerUnavailable
    }

    public let reason: Reason
    public let providerID: String
    public let feature: ModelFeature

    public init(reason: Reason, providerID: String, feature: ModelFeature) {
        self.reason = reason
        self.providerID = providerID
        self.feature = feature
    }
}

extension ModelRouteRefusal: LocalizedError {
    public var errorDescription: String? {
        switch reason {
        case .providerNotAllowed, .plainpostOnly: "This AI provider isn’t allowed here."
        case .mailContentNotAllowed: "This AI provider isn’t allowed to read your mail."
        case .providerUnavailable: "This AI provider isn’t available."
        }
    }
}

/// How a call ended.
public enum ModelCallOutcome: String, Codable, Sendable, CaseIterable {
    case completed
    /// The model's safety checks declined it.
    case refused
    case cancelled
    case failed

    /// The outcome `error` stands for; nil is a completed call.
    public init(_ error: (any Error)?) {
        switch error {
        case nil: self = .completed
        case is CancellationError: self = .cancelled
        case let error as URLError where error.code == .cancelled: self = .cancelled
        case let error as RemoteAIError:
            if case .refused = error.reason { self = .refused } else { self = .failed }
        default: self = .failed
        }
    }
}

/// One call's usage, as stored on this device.
public struct ModelUsage: Codable, Sendable, Equatable, Identifiable {
    public var id: UUID
    public var at: Date
    public var feature: ModelFeature
    public var dataClass: ModelDataClass
    public var priority: ModelPriority
    public var provider: String
    public var model: String
    /// Nil when the provider reports none (the on-device model, a reply without usage).
    public var tokens: ModelTokenUsage?
    /// From the request to the end of the reply.
    public var durationMilliseconds: Int
    public var actor: ModelCallActor
    public var runID: String?
    public var accountID: AccountID?
    public var billing: ModelBilling
    public var outcome: ModelCallOutcome

    public init(
        id: UUID = UUID(), at: Date, feature: ModelFeature, dataClass: ModelDataClass, priority: ModelPriority,
        provider: String, model: String, tokens: ModelTokenUsage?, durationMilliseconds: Int,
        actor: ModelCallActor, runID: String?, accountID: AccountID?, billing: ModelBilling, outcome: ModelCallOutcome
    ) {
        self.id = id
        self.at = at
        self.feature = feature
        self.dataClass = dataClass
        self.priority = priority
        self.provider = provider
        self.model = model
        self.tokens = tokens
        self.durationMilliseconds = durationMilliseconds
        self.actor = actor
        self.runID = runID
        self.accountID = accountID
        self.billing = billing
        self.outcome = outcome
    }
}

/// The seam every model adapter goes through.
public protocol ModelGateway: Sendable {
    /// Where `call` may go on `provider`, or a `ModelRouteRefusal`. Asked before any request
    /// is built.
    func route(_ call: ModelCall, provider: ModelProviderRef) throws -> ModelRoute
    /// Keeps one call's usage, after its response or stream ends (also when it failed).
    func record(_ usage: ModelUsage) async
}

/// The gateway for standalone use: the provider policy decides, usage goes to a store on this
/// device. A self-hosted or managed policy (§5.2) becomes another `policy` source.
public struct LocalModelGateway: ModelGateway {
    public let store: any ModelUsageStore
    private let policy: @Sendable () -> ProviderPolicy

    public init(policy: @escaping @Sendable () -> ProviderPolicy = { .standalone }, store: any ModelUsageStore) {
        self.policy = policy
        self.store = store
    }

    public func route(_ call: ModelCall, provider: ModelProviderRef) throws -> ModelRoute {
        if case let .deny(reason) = policy().decide(call, provider: provider) {
            throw ModelRouteRefusal(reason: reason, providerID: provider.id, feature: call.feature)
        }
        if provider.runsLocally {
            return ModelRoute(provider: provider, vendor: nil, endpoint: nil, billing: .onDevice)
        }
        guard let vendor = RemoteAIVendor(providerID: provider.id) else {
            throw ModelRouteRefusal(reason: .providerUnavailable, providerID: provider.id, feature: call.feature)
        }
        return ModelRoute(provider: provider, vendor: vendor, endpoint: vendor.endpoint, billing: .byok)
    }

    public func record(_ usage: ModelUsage) async {
        await store.append(usage)
    }
}

public enum ModelGateways {
    /// The gateway adapters use unless they are given one: today's standalone policy, usage
    /// kept in this device's Application Support folder (a temporary folder while tests run).
    public static let device = LocalModelGateway(store: FileModelUsageStore.device)
}

/// Times one call from its route to its end and records it once.
public struct ModelCallMeter: Sendable {
    public let route: ModelRoute
    private let gateway: any ModelGateway
    private let call: ModelCall
    private let model: String
    private let at: Date
    private let started: ContinuousClock.Instant

    /// Routes `call` (throwing the gateway's refusal) and starts the clock.
    /// The call's account and run default to `ModelCallContext.current`'s.
    public init(_ gateway: any ModelGateway, call: ModelCall, provider: ModelProviderRef, model: String) throws {
        var call = call
        let ambient = ModelCallContext.current
        if call.accountID == nil { call.accountID = ambient.accountID }
        if call.runID == nil { call.runID = ambient.runID }
        route = try gateway.route(call, provider: provider)
        self.gateway = gateway
        self.call = call
        self.model = model
        at = Date()
        started = .now
    }

    /// Records the call: `error` nil is a completed call.
    public func finish(tokens: ModelTokenUsage?, error: (any Error)?) async {
        await finish(tokens: tokens, outcome: ModelCallOutcome(error))
    }

    public func finish(tokens: ModelTokenUsage?, outcome: ModelCallOutcome) async {
        let elapsed = started.duration(to: .now).components
        let milliseconds = Int(elapsed.seconds) * 1000 + Int(elapsed.attoseconds / 1_000_000_000_000_000)
        await gateway.record(ModelUsage(
            at: at, feature: call.feature, dataClass: call.dataClass, priority: call.priority,
            provider: route.provider.id, model: model, tokens: tokens, durationMilliseconds: max(0, milliseconds),
            actor: call.actor, runID: call.runID, accountID: call.accountID, billing: route.billing, outcome: outcome
        ))
    }
}

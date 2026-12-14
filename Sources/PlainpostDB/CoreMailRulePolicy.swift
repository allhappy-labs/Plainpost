import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// Mute and block through the core (phase 5 plan, decision 13; P5-T2b): the rule factories, the recognisers and the
/// indexes are `core/policy/triage`'s, reached by the stateless requests `RuleIndex`, `MakeMuteRule` and
/// `MakeBlockRules`. The rules stay in the app DB (`mail_rules`): every request carries the ones the host holds,
/// read by the caller, and the core keeps no copy. The requests are pure, so any core of the process answers them;
/// the apps use the reader of the store's core file (`SQLiteMailStore.coreReads()`), as `ValidateInboxSplit` does.
public struct CoreMailRulePolicy: Sendable {
    private let client: @Sendable () throws -> CoreReadClient

    /// The policy on the reader of `store`'s core file, looked up per request (a host's install after construction
    /// counts).
    public init(store: SQLiteMailStore) {
        self.client = { try store.coreReads("CoreMailRulePolicy") }
    }

    public init(client: @escaping @Sendable () throws -> CoreReadClient) {
        self.client = client
    }

    /// No core (previews, a read-only session): every request fails, so nothing reads as muted or blocked and
    /// nothing can be made.
    public static let unavailable = CoreMailRulePolicy(client: {
        throw CoreReadBoundaryError.noCoreReader(function: "CoreMailRulePolicy.unavailable")
    })

    // MARK: Requests

    /// `RuleIndex`: the mutes among `rules` (each target's lowest-id rule, threads then senders, each by rule ID),
    /// the block rules' IDs, and one answer per lookup. A rule the core can't read is left out, as `EvaluateRules`
    /// leaves it out.
    public func index(rules: [MailRule], lookups: [MailRuleLookup] = []) throws -> MailRuleIndex {
        let records = try rules.prefix(CoreAPIV1.ruleIndexRulesMaxItems).map(Self.record)
        var answers: [MailRuleLookupAnswer] = []
        var mutes: [IndexedMuteRule] = []
        var blockRuleIDs: [String] = []
        // The request's lookups are bounded; a longer list goes in several requests over the same rules.
        var start = 0
        repeat {
            let batch = lookups[start..<min(start + CoreAPIV1.ruleIndexLookupsMaxItems, lookups.count)]
            guard case .ruleIndexResult(let result) = try client().call(.ruleIndex(.init(
                rules: records, lookups: batch.map(\.request)
            ))), result.answers.count == batch.count else { throw CoreReadClient.ReadError.unexpectedResult }
            if start == 0 {
                mutes = result.mutes.compactMap { mute in Self.target(mute.target).map { IndexedMuteRule(ruleID: mute.ruleID, target: $0) } }
                blockRuleIDs = result.blockRuleIDs
            }
            answers += result.answers.map { MailRuleLookupAnswer(ruleID: $0.ruleID, ruleIDs: $0.ruleIDs ?? []) }
            start += batch.count
        } while start < lookups.count
        return MailRuleIndex(mutes: mutes, blockRuleIDs: blockRuleIDs, answers: answers)
    }

    /// `MakeMuteRule`: the mute rule for `target` (Skip Inbox and Suppress Notification, "Muted: …"), with a new
    /// `rule_` ID and `now` at whole seconds.
    public func muteRule(for target: MuteTarget, now: Date) throws -> MailRule {
        guard let rule = try makeMuteRule(.init(target: Self.request(target), now: now.timeIntervalSince1970)) else {
            throw CoreReadClient.ReadError.unexpectedResult
        }
        return rule
    }

    /// The conversation Mute would mute: its root Message-ID (its first message's, else the first References entry
    /// of its newest) in `accountID`, named after `subject`. Nil when it has neither: such a conversation can't be
    /// muted. `messages` are oldest first.
    public func threadMuteTarget(messages: [MessageSummary], subject: String, accountID: AccountID) throws -> MuteTarget? {
        // Only the first and the newest message name the root.
        let ends = messages.count > 2 ? [messages[0], messages[messages.count - 1]] : messages
        guard !ends.isEmpty else { return nil }
        let request = CoreAPIV1.MakeMuteRule(
            target: .init(kind: .thread, subject: Self.bounded(subject, CoreAPIV1.muteTargetSubjectMaxLength),
                          accountID: accountID.rawValue),
            messages: ends.map(Self.identifiers), now: 0
        )
        guard let rule = try makeMuteRule(request), let root = rule.conditions.first?.value else { return nil }
        return .thread(rootMessageID: root, subject: subject, accountID: accountID)
    }

    /// `MakeBlockRules`: the block rule for `target` in `scope` (Move to Junk and Suppress Notification,
    /// "Blocked: …"), the address or domain as the rule stores it.
    public func blockRule(for target: BlockTarget, scope: MailRuleScope, now: Date) throws -> MailRule {
        let (kind, value): (CoreAPIV1.BlockTargetKind, String) = switch target {
        case .sender(let address): (.sender, address)
        case .domain(let domain): (.domain, domain)
        }
        guard case .makeBlockRulesResult(let result) = try client().call(.makeBlockRules(.init(
            blocks: [.init(target: .init(kind: kind, value: value), scope: Self.scope(scope))],
            now: now.timeIntervalSince1970
        ))), let record = result.rules.first else { throw CoreReadClient.ReadError.unexpectedResult }
        return try Self.rule(record)
    }

    private func makeMuteRule(_ request: CoreAPIV1.MakeMuteRule) throws -> MailRule? {
        guard case .makeMuteRuleResult(let result) = try client().call(.makeMuteRule(request)) else {
            throw CoreReadClient.ReadError.unexpectedResult
        }
        return try result.rule.map(Self.rule)
    }

    // MARK: Mapping

    /// The rule as its mail_rule.v1 record: the bytes `MailRuleRecordV1.encode` writes, which is what a synced copy
    /// carries.
    static func record(_ rule: MailRule) throws -> CoreAPIV1.MailRuleRecord {
        try JSONDecoder().decode(CoreAPIV1.MailRuleRecord.self, from: MailRuleRecordV1.encode(rule))
    }

    /// A record the core made, read as a synced record is (`MailRuleRecordV1.decode`).
    static func rule(_ record: CoreAPIV1.MailRuleRecord) throws -> MailRule {
        try MailRuleRecordV1.decode(JSONEncoder().encode(record))
    }

    static func scope(_ scope: MailRuleScope) -> CoreAPIV1.MailRuleScope {
        switch scope {
        case .allAccounts: .init(type: .allAccounts)
        case .account(let id): .init(type: .account, accountID: id.rawValue)
        }
    }

    static func request(_ target: MuteTarget) -> CoreAPIV1.MuteTarget {
        switch target {
        case .thread(let root, let subject, let accountID):
            .init(kind: .thread, rootMessageID: root, subject: bounded(subject, CoreAPIV1.muteTargetSubjectMaxLength),
                  accountID: accountID.rawValue)
        case .sender(let address):
            .init(kind: .sender, address: address)
        }
    }

    static func target(_ target: CoreAPIV1.MuteTarget) -> MuteTarget? {
        switch target.kind {
        case .thread:
            guard let root = target.rootMessageID, let account = target.accountID else { return nil }
            return .thread(rootMessageID: root, subject: target.subject ?? "", accountID: AccountID(account))
        case .sender:
            return target.address.map { .sender(address: $0) }
        }
    }

    /// A message's identity headers, within the request's bounds: an ID longer than the schema allows can't be a
    /// mute's root (the rule couldn't carry it either), so it is left out rather than failing the request.
    static func identifiers(_ message: MessageSummary) -> CoreAPIV1.MessageIdentifiers {
        func fits(_ id: String) -> Bool { id.unicodeScalars.count <= CoreAPIV1.messageIdentifiersReferencesItemMaxLength }
        return CoreAPIV1.MessageIdentifiers(
            rfcMessageID: message.rfcMessageID.flatMap { fits($0) ? $0 : nil },
            inReplyTo: message.inReplyTo.flatMap { fits($0) ? $0 : nil },
            references: Array(message.references.filter(fits).prefix(CoreAPIV1.messageIdentifiersReferencesMaxItems))
        )
    }

    static func bounded(_ text: String, _ limit: Int) -> String {
        text.unicodeScalars.count <= limit ? text : String(String.UnicodeScalarView(text.unicodeScalars.prefix(limit)))
    }
}

/// One `RuleIndex` question about the rules a request carries.
public enum MailRuleLookup: Hashable, Sendable {
    /// The mute of the conversation rooted at `rootMessageID` in `accountID`; with no account, the lowest-id one in
    /// any account.
    case muteThread(rootMessageID: String, accountID: AccountID?)
    /// The thread mute a conversation falls under: the first of its messages (oldest first) carrying a muted root in
    /// its Message-ID, In-Reply-To or References, in `accountID`'s mail when it is given.
    case muteThreadMatching(messages: [MessageSummary], accountID: AccountID?)
    /// The mute of a sender's address.
    case muteSender(address: String)
    /// The block rule catching `sender` in `accountID`: a sender rule before a domain rule (a domain rule for `x.com`
    /// catches `a@mail.x.com`), then the lowest rule ID.
    case block(sender: String, accountID: AccountID)
    /// `ruleID` and every block rule that blocks the same target in the same scope; just `ruleID` otherwise.
    case sameBlock(ruleID: String)

    var request: CoreAPIV1.RuleLookup {
        switch self {
        case .muteThread(let root, let accountID):
            .init(kind: .muteThread, rootMessageID: CoreMailRulePolicy.bounded(root, CoreAPIV1.ruleLookupRootMessageIDMaxLength),
                  accountID: accountID?.rawValue)
        case .muteThreadMatching(let messages, let accountID):
            .init(kind: .muteThreadMatching, accountID: accountID?.rawValue,
                  messages: messages.prefix(CoreAPIV1.ruleLookupMessagesMaxItems).map(CoreMailRulePolicy.identifiers))
        case .muteSender(let address):
            .init(kind: .muteSender, address: CoreMailRulePolicy.bounded(address, CoreAPIV1.ruleLookupAddressMaxLength))
        case .block(let sender, let accountID):
            .init(kind: .block, accountID: accountID.rawValue,
                  address: CoreMailRulePolicy.bounded(sender, CoreAPIV1.ruleLookupAddressMaxLength))
        case .sameBlock(let ruleID):
            .init(kind: .sameBlock, ruleID: ruleID)
        }
    }

    public static func == (lhs: Self, rhs: Self) -> Bool {
        switch (lhs, rhs) {
        case let (.muteThread(a, x), .muteThread(b, y)): a == b && x == y
        case let (.muteThreadMatching(a, x), .muteThreadMatching(b, y)): x == y && a.map(Identity.init) == b.map(Identity.init)
        case let (.muteSender(a), .muteSender(b)): a == b
        case let (.block(a, x), .block(b, y)): a == b && x == y
        case let (.sameBlock(a), .sameBlock(b)): a == b
        default: false
        }
    }

    public func hash(into hasher: inout Hasher) {
        switch self {
        case .muteThread(let root, let accountID): hasher.combine(0); hasher.combine(root); hasher.combine(accountID)
        case .muteThreadMatching(let messages, let accountID):
            hasher.combine(1); hasher.combine(messages.map(Identity.init)); hasher.combine(accountID)
        case .muteSender(let address): hasher.combine(2); hasher.combine(address)
        case .block(let sender, let accountID): hasher.combine(3); hasher.combine(sender); hasher.combine(accountID)
        case .sameBlock(let ruleID): hasher.combine(4); hasher.combine(ruleID)
        }
    }

    /// What a lookup reads of a message: its identity headers.
    private struct Identity: Hashable {
        let rfcMessageID: String?
        let inReplyTo: String?
        let references: [String]

        init(_ message: MessageSummary) {
            rfcMessageID = message.rfcMessageID
            inReplyTo = message.inReplyTo
            references = message.references
        }
    }
}

/// One mute `RuleIndex` found: the rule and what it mutes.
public struct IndexedMuteRule: Equatable, Sendable {
    public let ruleID: String
    public let target: MuteTarget

    public init(ruleID: String, target: MuteTarget) {
        self.ruleID = ruleID
        self.target = target
    }
}

/// One lookup's answer: the rule found (`ruleID`), or for `sameBlock` the rules (`ruleIDs`).
public struct MailRuleLookupAnswer: Equatable, Sendable {
    public let ruleID: String?
    public let ruleIDs: [String]

    public init(ruleID: String?, ruleIDs: [String]) {
        self.ruleID = ruleID
        self.ruleIDs = ruleIDs
    }
}

/// `RuleIndex`'s answer over one rules list.
public struct MailRuleIndex: Equatable, Sendable {
    /// Each muted target's rule (the lowest ID), threads then senders, each by rule ID.
    public let mutes: [IndexedMuteRule]
    /// Every block rule (a rule Block made, or one shaped exactly like it), sorted.
    public let blockRuleIDs: [String]
    /// One per lookup, in order.
    public let answers: [MailRuleLookupAnswer]

    public static let empty = MailRuleIndex(mutes: [], blockRuleIDs: [], answers: [])

    public init(mutes: [IndexedMuteRule], blockRuleIDs: [String], answers: [MailRuleLookupAnswer]) {
        self.mutes = mutes
        self.blockRuleIDs = blockRuleIDs
        self.answers = answers
    }
}

extension SQLiteMailStore {
    /// The root Message-IDs of the thread mutes, by the account each is in (the Muted view's conversations).
    public func mutedThreadRoots() throws -> [AccountID: [String]] {
        var roots: [AccountID: [String]] = [:]
        for case .thread(let root, _, let accountID) in try CoreMailRulePolicy(store: self)
            .index(rules: mailRulesNamingEveryLabel()).mutes.map(\.target) {
            roots[accountID, default: []].append(root)
        }
        return roots
    }
}

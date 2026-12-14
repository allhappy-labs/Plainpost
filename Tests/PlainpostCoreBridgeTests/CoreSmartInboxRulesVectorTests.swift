import Foundation
@testable import PlainpostCore
import PlainpostCoreBridge
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest

/// Protocol/smart-inbox-rules-v1 through the C archive (plan decision 15, P5-T2a): the Swift reader of the families
/// whose logic is the core's since P5-T2a, on macOS and the iOS simulator.
/// - split-validation-v1.json: `ValidateInboxSplit` (what `SQLiteMailStore.validatedInboxSplit` sends when a split is
///   saved);
/// - notification-record-v1.json: `NotificationFilterRecord` (the notification extension's record,
///   `NotificationMailFilterRecord.current`), with the splits as the host passes them: each fixture split decoded as
///   a stored payload is (`InboxSplit`'s decoder, as the one-time import reads the app DB's `inbox_splits`), one this
///   build can't read left out. The splits as given are sent too, where core-api-v1 can carry them, and must answer
///   the same: the core treats an unreadable split as absent itself (`triage.Readable`).
/// - mute-v1.json and block-v1.json (P5-T2b): `MakeMuteRule`, `MakeBlockRules` and `RuleIndex` (the mutes, the block
///   rules, and the muteThread, muteThreadMatching, muteSender, block and sameBlock lookups), with each fixture rule
///   sent as the host sends its stored rules (`CoreMailRulePolicy`: a `MailRule`, as `MailRuleRecordV1.encode` writes
///   it).
/// split-assignment-v1 needs stored mail: `PlainpostDBTests.CoreSplitAssignmentVectorTests` reads it through a store's
/// reader core. category-v1 keeps its Swift reader (the extension's classifier twin).
final class CoreSmartInboxRulesVectorTests: XCTestCase {
    private static let family = "smart-inbox-rules-v1"
    /// The vectors' queries parse or fail whatever the clock and zone (the Go reader fixes both too).
    private static let now = Date(timeIntervalSince1970: 1_794_312_000)
    private var core: PlainpostCore!
    private var directory: URL!

    override func setUpWithError() throws {
        directory = FileManager.default.temporaryDirectory.appendingPathComponent("core-triage-\(UUID().uuidString)")
        core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer))
    }

    override func tearDown() {
        core?.close()
        core = nil
        if let directory { try? FileManager.default.removeItem(at: directory) }
    }

    // MARK: split-validation-v1

    private struct ValidationInput: Decodable {
        let id: String
        let title: String
        let source: ProtocolJSON
    }

    func testVectorSmartInboxSplitValidationThroughTheCore() throws {
        try run("split-validation-v1.json") { vector in
            let input = try vector.decodeInput(ValidationInput.self)
            let source = try input.source.decode(CoreAPIV1.InboxSplitSource.self)
            guard case .validateInboxSplitResult(let result) = try call(.validateInboxSplit(.init(
                split: .init(id: input.id, title: input.title, source: source, position: 0, alsoShowInImportant: false),
                now: Self.now.timeIntervalSince1970, timeZone: "UTC"
            ))) else { throw ProtocolVectorError.failed(caseID: vector.id, underlying: "unexpected result") }
            if let error = result.error {
                var body: [String: ProtocolJSON] = ["code": .string(error.code.rawValue)]
                if let field = error.field { body["field"] = .string(field.rawValue) }
                return .object(["error": .object(body)])
            }
            let split = try XCTUnwrap(result.split)
            return .object(["split": .object([
                "id": .string(split.id), "title": .string(split.title), "source": try Self.json(split.source),
            ])])
        }
    }

    // MARK: notification-record-v1

    private struct PolicyRow: Decodable {
        let address: String
        let policy: String
    }

    private struct TimedOverride: Decodable {
        let address: String
        let target: String
        let updatedAt: String
    }

    private struct RecordInput: Decodable {
        let policies: [PolicyRow]
        let splits: [ProtocolJSON]
        let overrides: [TimedOverride]
        let smartInboxEnabled: Bool
    }

    func testVectorSmartInboxNotificationRecordThroughTheCore() throws {
        var leftOut = 0
        try run("notification-record-v1.json") { vector in
            let input = try vector.decodeInput(RecordInput.self)
            let overrides = try input.overrides.map {
                CoreAPIV1.SenderSplitOverride(
                    address: $0.address, target: $0.target,
                    updatedAt: try SwiftCapturedVectors.date($0.updatedAt).timeIntervalSince1970
                )
            }
            let hostSplits = input.splits.compactMap(Self.hostSplit)
            leftOut += input.splits.count - hostSplits.count
            let answer = try record(policies: input.policies, splits: hostSplits, overrides: overrides,
                                    smartInboxEnabled: input.smartInboxEnabled)
            // The splits as given, where the request can carry them: the core leaves out what it can't read.
            let given = input.splits.compactMap { try? $0.decode(CoreAPIV1.InboxSplit.self) }
            let direct = try record(policies: input.policies, splits: given, overrides: overrides,
                                    smartInboxEnabled: input.smartInboxEnabled)
            if direct != answer {
                throw ProtocolVectorError.mismatch(
                    caseID: vector.id, what: "the splits as given", actual: try SwiftCapturedVectors.json(direct),
                    expected: try SwiftCapturedVectors.json(answer)
                )
            }
            return answer
        }
        XCTAssertGreaterThan(leftOut, 0, "a case's unreadable split was left out by the host")
    }

    private func record(
        policies: [PolicyRow], splits: [CoreAPIV1.InboxSplit], overrides: [CoreAPIV1.SenderSplitOverride],
        smartInboxEnabled: Bool
    ) throws -> ProtocolJSON {
        guard case .notificationFilterRecordResult(let result) = try call(.notificationFilterRecord(.init(
            policies: policies.map { .init(address: $0.address, policy: $0.policy) },
            triage: .init(
                splits: splits, overrides: overrides, smartInboxEnabled: smartInboxEnabled, accounts: [], returns: [],
                now: Self.now.timeIntervalSince1970, timeZone: "UTC"
            )
        ))) else { throw CoreReadClientError.unexpectedResult }
        func sorted(_ values: [String]) -> ProtocolJSON { .array(values.sorted().map(ProtocolJSON.string)) }
        var accounts: [String: ProtocolJSON] = [:]
        for account in result.accounts {
            accounts[account.address] = .object([
                "policy": .string(account.policy.rawValue),
                "claimingCategories": sorted(account.claimingCategories),
                "pinnedImportant": sorted(account.pinnedImportant),
                "pinnedElsewhere": sorted(account.pinnedElsewhere),
            ])
        }
        return .object(["accounts": .object(accounts)])
    }

    /// A fixture split as the host reads a stored payload: `InboxSplit`'s decoder, nil for one this build can't
    /// read; then as core-api-v1 spells it.
    private static func hostSplit(_ json: ProtocolJSON) -> CoreAPIV1.InboxSplit? {
        guard case .object(var members) = json else { return nil }
        members["updatedAt"] = .number(0)
        guard let split = try? ProtocolJSON.object(members).decode(InboxSplit.self) else { return nil }
        let source: CoreAPIV1.InboxSplitSource
        switch split.source {
        case .category(let categories):
            source = .init(kind: .category, categories: categories.map(\.rawValue).sorted())
        case .label(let id):
            source = .init(kind: .label, labelID: id)
        case .filter(let criteria):
            source = .init(kind: .filter, criteria: criteria.map {
                .init(field: CoreAPIV1.InboxSplitCriterionField(rawValue: $0.field.rawValue)!, value: $0.value)
            })
        }
        return .init(
            id: split.id.rawValue, title: split.title, source: source, position: split.position,
            alsoShowInImportant: split.alsoShowInImportant
        )
    }

    // MARK: mute-v1 and block-v1

    private struct Condition: Decodable {
        let field: String
        let `operator`: String
        let value: String
    }

    private struct Scope: Decodable {
        let kind: String
        let accountID: String?
    }

    private struct Rule: Decodable {
        let id: String
        let name: String
        let isEnabled: Bool
        let scope: Scope
        let conditions: [Condition]
        let actions: [String]
        let labelIDs: [String]
    }

    private struct Target: Decodable {
        let kind: String
        let rootMessageID: String?
        let subject: String?
        let accountID: String?
        let address: String?
        let value: String?
    }

    private struct MessageIDs: Decodable {
        let rfcMessageID: String?
        let inReplyTo: String?
        let references: [String]
    }

    private struct RulesInput: Decodable {
        let op: String
        let target: Target?
        let scope: Scope?
        let rule: Rule?
        let rules: [Rule]?
        let messages: [MessageIDs]?
        let accountID: String?
        let address: String?
        let sender: String?
        let ruleID: String?
        let rootMessageID: String?
    }

    func testVectorSmartInboxMuteThroughTheCore() throws {
        try run("mute-v1.json") { vector in
            let input = try vector.decodeInput(RulesInput.self)
            switch input.op {
            case "rule":
                let target = try Self.required(input.target, "target")
                let rule = try makeMuteRule(.init(
                    target: .init(kind: try Self.muteKind(target.kind), rootMessageID: target.rootMessageID,
                                  subject: target.subject, accountID: target.accountID, address: target.address),
                    now: 0
                ))
                return .object(["rule": try Self.json(try XCTUnwrap(rule))])
            case "target":
                let rule = try Self.required(input.rule, "rule")
                let index = try ruleIndex([rule], lookups: [])
                let target = index.mutes.first { $0.ruleID == rule.id }?.target
                return .object(["target": try target.map(Self.json) ?? .null])
            case "root":
                let messages = try Self.required(input.messages, "messages").map(Self.identifiers)
                // The host asks only for a conversation it shows: one with no messages has no root.
                guard !messages.isEmpty else { return .object(["rootMessageID": .null]) }
                let rule = try makeMuteRule(.init(
                    target: .init(kind: .thread, subject: "", accountID: "acc"), messages: messages, now: 0
                ))
                return .object(["rootMessageID": rule?.conditions.first.map { .string($0.value) } ?? .null])
            case "index":
                let index = try ruleIndex(try Self.required(input.rules, "rules"), lookups: [])
                return .object(["ruleIDs": .array(index.mutes.map { .string($0.ruleID) })])
            case "threadRule":
                return try answer(input, .init(
                    kind: .muteThreadMatching, accountID: input.accountID,
                    messages: try Self.required(input.messages, "messages").map(Self.identifiers)
                ))
            case "rootRule":
                return try answer(input, .init(
                    kind: .muteThread, rootMessageID: try Self.required(input.rootMessageID, "rootMessageID"),
                    accountID: input.accountID
                ))
            case "senderRule":
                return try answer(input, .init(kind: .muteSender, address: try Self.required(input.address, "address")))
            default:
                throw SwiftCapturedVectors.Unreadable(description: "unknown op \(input.op)")
            }
        }
    }

    func testVectorSmartInboxBlockThroughTheCore() throws {
        try run("block-v1.json") { vector in
            let input = try vector.decodeInput(RulesInput.self)
            switch input.op {
            case "rule":
                let target = try Self.required(input.target, "target")
                let kind = try XCTUnwrap(CoreAPIV1.BlockTargetKind(rawValue: target.kind), "block target \(target.kind)")
                guard case .makeBlockRulesResult(let result) = try call(.makeBlockRules(.init(
                    blocks: [.init(target: .init(kind: kind, value: try Self.required(target.value, "target.value")),
                                   scope: try Self.scope(try Self.required(input.scope, "scope")))],
                    now: 0
                ))), let rule = result.rules.first else { throw CoreReadClientError.unexpectedResult }
                return .object(["rule": try Self.json(rule)])
            case "isBlockRule":
                let rule = try Self.required(input.rule, "rule")
                return .object(["isBlockRule": .bool(try ruleIndex([rule], lookups: []).blockRuleIDs.contains(rule.id))])
            case "sameRules":
                let index = try ruleIndex(try Self.required(input.rules, "rules"), lookups: [
                    .init(kind: .sameBlock, ruleID: try Self.required(input.ruleID, "ruleID")),
                ])
                return .object(["ruleIDs": .array((index.answers.first?.ruleIDs ?? []).map(ProtocolJSON.string))])
            case "match":
                return try answer(input, .init(
                    kind: .block, accountID: try Self.required(input.accountID, "accountID"),
                    address: try Self.required(input.sender, "sender")
                ))
            default:
                throw SwiftCapturedVectors.Unreadable(description: "unknown op \(input.op)")
            }
        }
    }

    /// One lookup over the case's rules: `{"ruleID": …}`.
    private func answer(_ input: RulesInput, _ lookup: CoreAPIV1.RuleLookup) throws -> ProtocolJSON {
        let index = try ruleIndex(try Self.required(input.rules, "rules"), lookups: [lookup])
        return .object(["ruleID": index.answers.first?.ruleID.map(ProtocolJSON.string) ?? .null])
    }

    private func ruleIndex(_ rules: [Rule], lookups: [CoreAPIV1.RuleLookup]) throws -> CoreAPIV1.RuleIndexResult {
        guard case .ruleIndexResult(let result) = try call(.ruleIndex(.init(
            rules: try rules.map(Self.record), lookups: lookups
        ))) else { throw CoreReadClientError.unexpectedResult }
        return result
    }

    private func makeMuteRule(_ request: CoreAPIV1.MakeMuteRule) throws -> CoreAPIV1.MailRuleRecord? {
        guard case .makeMuteRuleResult(let result) = try call(.makeMuteRule(request)) else {
            throw CoreReadClientError.unexpectedResult
        }
        return result.rule
    }

    private static func required<T>(_ value: T?, _ name: String) throws -> T {
        guard let value else { throw SwiftCapturedVectors.Unreadable(description: "input needs \(name)") }
        return value
    }

    private static func muteKind(_ kind: String) throws -> CoreAPIV1.MuteTargetKind {
        guard let kind = CoreAPIV1.MuteTargetKind(rawValue: kind) else {
            throw SwiftCapturedVectors.Unreadable(description: "unknown mute target \(kind)")
        }
        return kind
    }

    private static func swiftScope(_ scope: Scope) throws -> MailRuleScope {
        switch scope.kind {
        case "allAccounts": return .allAccounts
        case "account": return .account(AccountID(try required(scope.accountID, "scope.accountID")))
        default: throw SwiftCapturedVectors.Unreadable(description: "unknown scope \(scope.kind)")
        }
    }

    private static func scope(_ scope: Scope) throws -> CoreAPIV1.MailRuleScope {
        switch try swiftScope(scope) {
        case .allAccounts: .init(type: .allAccounts)
        case .account(let id): .init(type: .account, accountID: id.rawValue)
        }
    }

    /// A fixture rule as the host sends a stored one: the app's `MailRule` (whose conditions trim their values), as
    /// `MailRuleRecordV1.encode` writes it.
    private static func record(_ rule: Rule) throws -> CoreAPIV1.MailRuleRecord {
        let epoch = Date(timeIntervalSince1970: 0)
        let swift = MailRule(
            id: rule.id, name: rule.name, isEnabled: rule.isEnabled, scope: try swiftScope(rule.scope),
            conditions: try rule.conditions.enumerated().map { index, condition in
                guard let field = MailRuleConditionField(rawValue: condition.field),
                      let op = MailRuleConditionOperator(rawValue: condition.operator) else {
                    throw SwiftCapturedVectors.Unreadable(description: "unknown condition \(condition.field) \(condition.operator)")
                }
                return MailRuleCondition(id: "c\(index)", field: field, operator: op, value: condition.value)
            },
            actions: Set(try rule.actions.map { raw in
                guard let action = MailRuleAction(rawValue: raw) else {
                    throw SwiftCapturedVectors.Unreadable(description: "unknown action \(raw)")
                }
                return action
            }),
            labelIDs: rule.labelIDs, createdAt: epoch, updatedAt: epoch
        )
        return try JSONDecoder().decode(CoreAPIV1.MailRuleRecord.self, from: MailRuleRecordV1.encode(swift))
    }

    private static func identifiers(_ ids: MessageIDs) -> CoreAPIV1.MessageIdentifiers {
        .init(rfcMessageID: ids.rfcMessageID, inReplyTo: ids.inReplyTo, references: ids.references)
    }

    /// A rule as the vectors write it; the factories' random IDs and the timestamps are left out.
    private static func json(_ rule: CoreAPIV1.MailRuleRecord) throws -> ProtocolJSON {
        var scope: [String: ProtocolJSON] = ["kind": .string(rule.scope.type.rawValue)]
        if let account = rule.scope.accountID { scope["accountID"] = .string(account) }
        return .object([
            "name": .string(rule.name),
            "isEnabled": .bool(rule.isEnabled),
            "scope": .object(scope),
            "conditions": .array(rule.conditions.map {
                .object(["field": .string($0.field.rawValue), "operator": .string($0.operator.rawValue), "value": .string($0.value)])
            }),
            "actions": .array(rule.actions.map(\.rawValue).sorted().map(ProtocolJSON.string)),
            "labelIDs": .array(rule.labelIDs.map(ProtocolJSON.string)),
        ])
    }

    private static func json(_ target: CoreAPIV1.MuteTarget) throws -> ProtocolJSON {
        try JSONDecoder().decode(ProtocolJSON.self, from: JSONEncoder().encode(target))
    }

    // MARK: Helpers

    private enum CoreReadClientError: Error { case unexpectedResult, failed(String) }

    private func call(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        let raw = try core.callRaw(JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: request)))
        let response = try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw)
        guard response.ok, let result = response.result else {
            throw CoreReadClientError.failed(response.error.map { "\($0.code.rawValue): \($0.message)" } ?? "no result")
        }
        return result
    }

    private func run(_ file: String, _ body: (ProtocolVectorCase) throws -> ProtocolJSON) throws {
        let result = try ProtocolVectors.forEachCase(family: Self.family, file: file) { vector in
            try SwiftCapturedVectors.check(try body(vector), vector, family: Self.family, file: file)
        }
        XCTAssertGreaterThan(result.ran, 0)
    }

    private static func json(_ source: CoreAPIV1.InboxSplitSource) throws -> ProtocolJSON {
        try JSONDecoder().decode(ProtocolJSON.self, from: JSONEncoder().encode(source))
    }
}

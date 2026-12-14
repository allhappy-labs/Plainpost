import Foundation

public enum MailRuleRecordError: Error, Equatable, Sendable {
    case invalid
}

/// The synced form of a mail rule (`mail_rule.v1`), shared with the Sync Node's Go
/// decoder (`internal/node/rules`). Pinned by `Protocol/mail-rules-v1/fixtures/rules-v1.json`.
public enum MailRuleRecordV1 {
    public static let kind = "mail_rule.v1"

    struct Wire: Codable {
        struct Scope: Codable {
            let type: String
            let accountID: String?
        }
        struct Condition: Codable {
            let id: String
            let field: String
            let `operator`: String
            let value: String
        }
        let kind: String
        let id: String
        let name: String
        let isEnabled: Bool
        let scope: Scope
        let conditions: [Condition]
        let actions: [String]
        let labelIDs: [String]
        let createdAt: String
        let updatedAt: String
    }

    /// Whole-second RFC 3339 timestamps. A formatter per call: `ISO8601DateFormatter` isn't `Sendable`.
    public static func timestamp(from date: Date) -> String {
        makeTimestampFormatter().string(from: date)
    }

    /// Only the canonical form `encode` writes (UTC `Z`, whole seconds, a real date): the
    /// formatter alone also accepts offsets and rolls "February 30th" over, which the Node
    /// would reject.
    static func date(fromTimestamp text: String) -> Date? {
        let formatter = makeTimestampFormatter()
        guard let date = formatter.date(from: text), formatter.string(from: date) == text else { return nil }
        return date
    }

    private static func makeTimestampFormatter() -> ISO8601DateFormatter {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        return formatter
    }

    /// Canonical bytes: sorted keys, sorted unique actions and labels, whole-second UTC.
    /// `extraLabelIDs` are labels this device doesn't have, kept for the round trip.
    public static func encode(_ rule: MailRule, extraLabelIDs: [String] = []) throws -> Data {
        let scope: Wire.Scope = switch rule.scope {
        case .allAccounts: Wire.Scope(type: "allAccounts", accountID: nil)
        case .account(let id): Wire.Scope(type: "account", accountID: id.rawValue)
        }
        let wire = Wire(
            kind: kind, id: rule.id, name: rule.name, isEnabled: rule.isEnabled, scope: scope,
            conditions: rule.conditions.map {
                Wire.Condition(id: $0.id, field: $0.field.rawValue, operator: $0.operator.rawValue, value: $0.value)
            },
            actions: rule.actions.map(\.rawValue).sorted(),
            labelIDs: Array(Set(rule.labelIDs + extraLabelIDs)).sorted(),
            createdAt: timestamp(from: rule.createdAt),
            updatedAt: timestamp(from: rule.updatedAt)
        )
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return try encoder.encode(wire)
    }

    /// A strict decode: the right kind, known enum values, valid timestamps, then the same
    /// validation and normalization as a locally saved rule.
    public static func decode(_ data: Data) throws -> MailRule {
        guard let wire = try? JSONDecoder().decode(Wire.self, from: data), wire.kind == kind, !wire.id.isEmpty,
              let createdAt = date(fromTimestamp: wire.createdAt),
              let updatedAt = date(fromTimestamp: wire.updatedAt) else {
            throw MailRuleRecordError.invalid
        }
        let scope: MailRuleScope
        switch (wire.scope.type, wire.scope.accountID) {
        case ("allAccounts", nil): scope = .allAccounts
        case ("account", let id?) where !id.isEmpty: scope = .account(AccountID(id))
        default: throw MailRuleRecordError.invalid
        }
        var conditions: [MailRuleCondition] = []
        for condition in wire.conditions {
            guard let field = MailRuleConditionField(rawValue: condition.field),
                  let op = MailRuleConditionOperator(rawValue: condition.operator) else {
                throw MailRuleRecordError.invalid
            }
            conditions.append(MailRuleCondition(id: condition.id, field: field, operator: op, value: condition.value))
        }
        var actions = Set<MailRuleAction>()
        for raw in wire.actions {
            guard let action = MailRuleAction(rawValue: raw) else { throw MailRuleRecordError.invalid }
            actions.insert(action)
        }
        do {
            return try MailRule.validated(
                id: wire.id, name: wire.name, isEnabled: wire.isEnabled, scope: scope,
                conditions: conditions, actions: actions, labelIDs: wire.labelIDs,
                createdAt: createdAt, updatedAt: updatedAt
            )
        } catch {
            throw MailRuleRecordError.invalid
        }
    }

    /// Every label the record names, including ones this device lacks.
    public static func labelIDs(in data: Data) throws -> [String] {
        guard let wire = try? JSONDecoder().decode(Wire.self, from: data) else { throw MailRuleRecordError.invalid }
        return Array(Set(wire.labelIDs)).sorted()
    }
}

/// A device's request that the Node apply a rule to existing Inbox mail of its accounts.
/// The record ID is the run ID. Deleting the record before the Node takes it (15 s)
/// cancels it.
public enum MailRuleApplyRecordV1 {
    public static let kind = "mail_rule_apply.v1"

    struct Wire: Codable {
        let kind: String
        let runID: String
        let ruleID: String
        let requestedAt: String
    }

    public static func encode(runID: String, ruleID: String, requestedAt: Date) throws -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return try encoder.encode(Wire(
            kind: kind, runID: runID, ruleID: ruleID,
            requestedAt: MailRuleRecordV1.timestamp(from: requestedAt)
        ))
    }
}

/// What the Node has done with one rule, written by the Node (record ID = rule ID). Only
/// decoded here: a device never writes one.
public struct MailRuleNodeStatusV1: Decodable, Equatable, Sendable {
    public static let kind = "mail_rule_status.v1"

    public let ruleID: String
    public let applied: Int
    public let failed: Int
    public let skipped: Int
    public let lastError: String
    public let noJunkFolderAccountIDs: [String]
    public let updatedAt: String

    public static func decode(_ data: Data) throws -> MailRuleNodeStatusV1 {
        struct Kind: Decodable { let kind: String }
        guard (try? JSONDecoder().decode(Kind.self, from: data))?.kind == kind,
              let status = try? JSONDecoder().decode(Self.self, from: data) else {
            throw MailRuleRecordError.invalid
        }
        return status
    }
}

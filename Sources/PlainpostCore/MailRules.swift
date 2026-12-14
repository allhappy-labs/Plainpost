import Foundation

public enum MailRuleScope: Equatable, Codable, Sendable {
    case allAccounts
    case account(AccountID)

    public func includes(_ accountID: AccountID) -> Bool {
        switch self {
        case .allAccounts:
            true
        case .account(let scopedID):
            scopedID == accountID
        }
    }
}

public enum MailRuleConditionField: String, Codable, CaseIterable, Sendable {
    case from
    case recipients
    case subject
    /// One conversation, by its root's Message-ID. Only Mute makes it.
    case thread
}

public enum MailRuleConditionOperator: String, Codable, CaseIterable, Sendable {
    case emailIs
    case domainIs
    case contains
    case threadIs
}

public struct MailRuleCondition: Equatable, Codable, Identifiable, Sendable {
    public let id: String
    public let field: MailRuleConditionField
    public let `operator`: MailRuleConditionOperator
    public let value: String

    public init(
        id: String = UUID().uuidString.lowercased(),
        field: MailRuleConditionField,
        operator: MailRuleConditionOperator,
        value: String
    ) {
        self.id = id
        self.field = field
        self.operator = `operator`
        self.value = value.trimmingCharacters(in: .whitespacesAndNewlines)
    }
}

public enum MailRuleAction: String, Codable, CaseIterable, Hashable, Sendable {
    case skipInbox
    case markAsRead
    case suppressNotification
    case moveToJunk
}

/// What a rule runs over (core-account-registry design §3, CR-9; Protocol/mail-rules-v1 routing-v1): the core's
/// sync pass over new Inbox mail, or Apply to Existing and Block's existing mail.
public enum MailRulePass: String, Sendable {
    case newMail
    case existingMail
}

/// Where an account's mail rules run, as the core decides it (`MailRuleRoutes`). The shells read it and never
/// branch on the account's mode for rules.
public enum MailRuleRoute: Equatable, Sendable {
    /// This device runs them: a Direct account.
    case device
    /// The account's Sync Node runs them, in fallback too (spec D8); `nodeID` is the Node the account names.
    case node(nodeID: String?)
    /// Neither runs them here now. `reason` is the core's: `connecting` (the Node's capabilities not read yet),
    /// `nodeLacksFeature` (an older Node), `checkFailed`.
    case none(reason: String)

    /// The account's rules are its Node's.
    public var isNode: Bool {
        switch self {
        case .device, .none: false
        default: true
        }
    }

    /// The Node the account names, for a node route.
    public var nodeID: String? {
        switch self {
        case .node(let nodeID): nodeID
        default: nil
        }
    }
}

/// Where a scope's rules run, as one answer (`MailRuleRoutesResult.location`, mail-rules-v1 `location-v1`, #82): the
/// core takes its accounts' routes together. `none` names the most definite reason one of them has
/// (`nodeLacksFeature` before `checkFailed` before `connecting`), so a Node not read yet is never told to update.
public enum MailRuleLocation: Equatable, Sendable {
    case device
    case node
    case nodeAndDevice
    case none(reason: String)
}

public enum MailRuleValidationError: Error, Equatable, Sendable {
    case missingName
    case missingConditions
    case emptyConditionValue
    case invalidConditionOperator
    case missingActions
}

public struct MailRuleActionCounts: Equatable, Sendable {
    public let archiveCount: Int
    public let markReadCount: Int
    public let junkCount: Int

    public init(archiveCount: Int = 0, markReadCount: Int = 0, junkCount: Int = 0) {
        self.archiveCount = archiveCount
        self.markReadCount = markReadCount
        self.junkCount = junkCount
    }
}

public struct MailRuleExistingMatch: Equatable, Identifiable, Sendable {
    public var id: String { messageID.rawValue }
    public let messageID: MessageID
    public let accountID: AccountID
    public let subject: String
    public let sender: EmailAddress
    public let actions: Set<MailRuleAction>
    public let labelIDs: [String]

    public init(
        messageID: MessageID,
        accountID: AccountID,
        subject: String,
        sender: EmailAddress,
        actions: Set<MailRuleAction>,
        labelIDs: [String] = []
    ) {
        self.messageID = messageID
        self.accountID = accountID
        self.subject = subject
        self.sender = sender
        self.actions = actions
        self.labelIDs = Array(Set(labelIDs)).sorted()
    }
}

public struct MailRuleExistingPreview: Equatable, Sendable {
    public let ruleID: String
    public let matches: [MailRuleExistingMatch]
    public let countsByAccount: [AccountID: MailRuleActionCounts]
    /// Sync Node accounts whose matches are their Node's to move (spec D8). Their matches
    /// go to the Node; every other match runs on this device.
    public let nodeAccountIDs: Set<AccountID>

    public init(
        ruleID: String,
        matches: [MailRuleExistingMatch],
        countsByAccount: [AccountID: MailRuleActionCounts],
        nodeAccountIDs: Set<AccountID> = []
    ) {
        self.ruleID = ruleID
        self.matches = matches
        self.countsByAccount = countsByAccount
        self.nodeAccountIDs = nodeAccountIDs
    }

    public var archiveCount: Int {
        matches.filter { $0.actions.contains(.skipInbox) }.count
    }

    public var markReadCount: Int {
        matches.filter { $0.actions.contains(.markAsRead) }.count
    }

    public var junkCount: Int {
        matches.filter { $0.actions.contains(.moveToJunk) }.count
    }
}

public struct MailRuleRun: Equatable, Identifiable, Sendable {
    public let id: String
    public let ruleID: String
    public let messageIDs: [MessageID]
    public let totalItemCount: Int
    public let enqueuedItemCount: Int
    public let completedItemCount: Int
    public let failedItemCount: Int

    public init(
        id: String,
        ruleID: String,
        messageIDs: [MessageID],
        totalItemCount: Int,
        enqueuedItemCount: Int,
        completedItemCount: Int,
        failedItemCount: Int
    ) {
        self.id = id
        self.ruleID = ruleID
        self.messageIDs = messageIDs
        self.totalItemCount = totalItemCount
        self.enqueuedItemCount = enqueuedItemCount
        self.completedItemCount = completedItemCount
        self.failedItemCount = failedItemCount
    }
}

public struct MailRuleCandidateMessage: Equatable, Sendable {
    public let message: MessageSummary
    public let accountID: AccountID

    public init(message: MessageSummary, accountID: AccountID) {
        self.message = message
        self.accountID = accountID
    }
}

public struct MailRule: Equatable, Codable, Identifiable, Sendable {
    public let id: String
    public var name: String
    public var isEnabled: Bool
    public var scope: MailRuleScope
    public var conditions: [MailRuleCondition]
    public var actions: Set<MailRuleAction>
    public var labelIDs: [String]
    public let createdAt: Date
    public var updatedAt: Date

    public static func validated(
        id: String = UUID().uuidString.lowercased(),
        name: String,
        isEnabled: Bool = true,
        scope: MailRuleScope,
        conditions: [MailRuleCondition],
        actions: Set<MailRuleAction>,
        labelIDs: [String] = [],
        createdAt: Date = Date(),
        updatedAt: Date = Date()
    ) throws -> MailRule {
        let trimmedName = name.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedName.isEmpty else {
            throw MailRuleValidationError.missingName
        }
        guard !conditions.isEmpty else {
            throw MailRuleValidationError.missingConditions
        }
        // Checked after normalizing: a domain of only "@" signs is empty.
        let normalizedConditions = conditions.map(Self.normalized)
        guard normalizedConditions.allSatisfy({ !$0.value.isEmpty }) else {
            throw MailRuleValidationError.emptyConditionValue
        }
        guard conditions.allSatisfy(Self.hasValidOperator) else {
            throw MailRuleValidationError.invalidConditionOperator
        }
        guard !actions.isEmpty || !labelIDs.isEmpty || !isEnabled else {
            throw MailRuleValidationError.missingActions
        }
        return MailRule(
            id: id,
            name: trimmedName,
            isEnabled: isEnabled,
            scope: scope,
            conditions: normalizedConditions,
            actions: actions,
            labelIDs: Array(Set(labelIDs)).sorted(),
            createdAt: createdAt,
            updatedAt: updatedAt
        )
    }

    /// A domain as rules store it: lowercased, without any leading "@" or the spaces around
    /// them, so normalizing it again changes nothing ("@ @X.com" and "@@x.com" are "x.com").
    /// The Node's `validate` does the same.
    public static func normalizedDomain(_ value: String) -> String {
        var domain = value.lowercased().trimmingCharacters(in: .whitespacesAndNewlines)
        while domain.hasPrefix("@") {
            domain = String(domain.dropFirst()).trimmingCharacters(in: .whitespacesAndNewlines)
        }
        return domain
    }

    /// A Message-ID as thread rules compare it: trimmed, without its angle brackets (every
    /// enclosing pair), lowercased ("<Root@X.com>" and "<<root@x.com>>" are "root@x.com").
    /// Normalizing it again changes nothing, so a record's value reads the same after a round
    /// trip. The brackets are scalars, not Characters, so a mark after "<" stays with the ID
    /// ("<\u{301}a>" is "\u{301}a"). The Node's `validate` and evaluator do the same
    /// (rules-v1 thread vectors).
    public static func normalizedMessageID(_ value: String) -> String {
        var id = value.trimmingCharacters(in: .whitespacesAndNewlines)
        while true {
            let scalars = id.unicodeScalars
            guard scalars.first == "<", scalars.last == ">",
                  scalars.index(after: scalars.startIndex) < scalars.endIndex else { break }
            id = String(String.UnicodeScalarView(scalars.dropFirst().dropLast()))
                .trimmingCharacters(in: .whitespacesAndNewlines)
        }
        return id.lowercased()
    }

    private static func hasValidOperator(_ condition: MailRuleCondition) -> Bool {
        switch (condition.field, condition.operator) {
        case (.from, .emailIs), (.from, .domainIs),
             (.recipients, .emailIs), (.recipients, .domainIs),
             (.subject, .contains),
             (.thread, .threadIs):
            true
        default:
            false
        }
    }

    private static func normalized(_ condition: MailRuleCondition) -> MailRuleCondition {
        let value: String
        switch condition.operator {
        case .emailIs:
            value = condition.value.lowercased()
        case .domainIs:
            value = normalizedDomain(condition.value)
        case .contains:
            value = condition.value
        case .threadIs:
            value = normalizedMessageID(condition.value)
        }
        return MailRuleCondition(
            id: condition.id,
            field: condition.field,
            operator: condition.operator,
            value: value
        )
    }
}

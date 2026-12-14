import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// The label and rule-bookkeeping reads (core-api-v1 `Labels` … `MessagesInTrashOrSpam`, P5-r3), typed as the
/// store's values. The app DB's rules, rule runs and user-record bookkeeping stay with the store, which joins them
/// with these rows in Swift (plan decision 6).
extension CoreReadClient {
    /// `Labels`: every label, or those of `ids`, or those `effectiveFor` an account sees; in the catalog order
    /// (labels for every account first, then title, then id) or by `title`.
    public func labels(
        ids: [String]? = nil, effectiveFor accountID: AccountID? = nil, titleOrder: Bool = false
    ) throws -> [CoreAPIV1.LabelRecord] {
        guard case .labelsResult(let result) = try call(.labels(.init(
            ids: ids, effectiveFor: accountID?.rawValue, order: titleOrder ? .title : nil
        ))) else { throw ReadError.unexpectedResult }
        return result.labels
    }

    /// `LabelAssignments`: the rows every filter given matches; with `messageIDs`, each stored message's label
    /// account too.
    public func labelRows(
        messageIDs: [MessageID]? = nil, labelID: String? = nil, ruleID: String? = nil
    ) throws -> CoreAPIV1.LabelAssignmentsResult {
        guard case .labelAssignmentsResult(let result) = try call(.labelAssignments(.init(
            messageIDs: messageIDs?.map(\.rawValue), labelID: labelID, ruleID: ruleID
        ))) else { throw ReadError.unexpectedResult }
        return result
    }

    /// `LabelAssignments` as a submit (cancelled with its task).
    public func labelRowsSubmitted(messageIDs: [MessageID]) async throws -> CoreAPIV1.LabelAssignmentsResult {
        guard case .labelAssignmentsResult(let result) = try await submit(.labelAssignments(.init(
            messageIDs: messageIDs.map(\.rawValue)
        ))) else { throw ReadError.unexpectedResult }
        return result
    }

    /// `Labels` by title, as a submit.
    public func labelsSubmitted(effectiveFor accountID: AccountID, titleOrder: Bool) async throws -> [CoreAPIV1.LabelRecord] {
        guard case .labelsResult(let result) = try await submit(.labels(.init(
            effectiveFor: accountID.rawValue, order: titleOrder ? .title : nil
        ))) else { throw ReadError.unexpectedResult }
        return result.labels
    }

    /// `LabelUsage`; `scopeMessages` (a Smart Inbox reclassification's size) is a count over the scope's mail, so
    /// it is a submit.
    public func labelUsage(labelID: String) throws -> CoreAPIV1.LabelUsageResult {
        guard case .labelUsageResult(let result) = try call(.labelUsage(.init(labelID: labelID)))
        else { throw ReadError.unexpectedResult }
        return result
    }

    public func labelUsageWithScope(labelID: String) async throws -> CoreAPIV1.LabelUsageResult {
        guard case .labelUsageResult(let result) = try await submit(.labelUsage(.init(labelID: labelID, scopeMessages: true)))
        else { throw ReadError.unexpectedResult }
        return result
    }

    /// `RuleActions`: the messages' rule actions and whether each hold was let go.
    public func ruleActions(_ messageIDs: [MessageID]) throws -> [CoreAPIV1.RuleActionRow] {
        guard case .ruleActionsResult(let result) = try call(.ruleActions(.init(messageIDs: messageIDs.map(\.rawValue))))
        else { throw ReadError.unexpectedResult }
        return result.actions
    }

    /// `RuleRunItems`: a run's items (those in `states`), and the core jobs they queued, by ID.
    public func ruleRunItems(runID: String, states: [String]? = nil) throws -> CoreAPIV1.RuleRunItemsResult {
        guard case .ruleRunItemsResult(let result) = try call(.ruleRunItems(.init(runID: runID, states: states)))
        else { throw ReadError.unexpectedResult }
        return result
    }

    /// `MailRuleRunStatus` (#82): an existing-mail run's counts and messages; an unknown run is
    /// `PlainpostError.notFound`.
    public func mailRuleRunStatus(runID: String) throws -> CoreAPIV1.MailRuleRunState {
        let result: CoreAPIV1.Result
        do {
            result = try call(.mailRuleRunStatus(.init(runID: runID)))
        } catch ReadError.failed(let code, let message) where code == CoreAPIV1.CoreErrorCode.notFound.rawValue {
            throw PlainpostError.notFound(message)
        }
        guard case .mailRuleRunStatusResult(let status) = result else { throw ReadError.unexpectedResult }
        return status.run
    }

    /// `RuleCandidates`, every page.
    public func ruleCandidates(accountID: AccountID?) throws -> [MailRuleCandidateMessage] {
        let pageSize = CoreAPIV1.ruleCandidatesLimitMaximum
        var candidates: [MailRuleCandidateMessage] = []
        var after: CoreAPIV1.RuleCandidateCursor?
        while true {
            guard case .ruleCandidatesResult(let result) = try call(.ruleCandidates(.init(
                accountID: accountID?.rawValue, after: after, limit: pageSize
            ))) else { throw ReadError.unexpectedResult }
            candidates += result.candidates.map {
                MailRuleCandidateMessage(message: CoreReadMapping.summary($0.message), accountID: AccountID($0.accountID))
            }
            guard result.candidates.count == pageSize, let last = result.candidates.last?.message else { return candidates }
            after = .init(sentAt: last.sentAt ?? 0, id: last.id)
        }
    }

    /// `MailRuleRoutes` (CR-9): where each account's rules run for `pass`, by account, 200 accounts a request.
    public func mailRuleRoutes(_ accountIDs: [AccountID], pass: MailRulePass) throws -> [AccountID: MailRuleRoute] {
        let unique = Array(Set(accountIDs)).sorted { $0.rawValue < $1.rawValue }
        let size = CoreAPIV1.mailRuleRoutesAccountIDsMaxItems
        var routes: [AccountID: MailRuleRoute] = [:]
        for start in stride(from: 0, to: unique.count, by: size) {
            let chunk = unique[start..<min(start + size, unique.count)]
            guard case .mailRuleRoutesResult(let result) = try call(.mailRuleRoutes(.init(
                accountIDs: chunk.map(\.rawValue), pass: pass == .newMail ? .newMail : .existingMail
            ))) else { throw ReadError.unexpectedResult }
            for answer in result.routes {
                // An unknown route (a newer core) runs nothing here.
                let route: MailRuleRoute = answer.route == .device ? .device
                    : answer.route == CoreAPIV1.MailRuleRouteKind.node ? .node(nodeID: answer.nodeID)
                    : .none(reason: answer.reason?.rawValue ?? "checkFailed")
                routes[AccountID(answer.accountID)] = route
            }
        }
        return routes
    }

    /// `MailRuleRoutes`' `location` (#82): where the rules of a scope of `accountIDs` run for `pass`, as one answer
    /// (no accounts: this device). One request carries the scope (at most `mailRuleRoutesAccountIDsMaxItems`
    /// accounts, which no device reaches).
    public func mailRuleLocation(_ accountIDs: [AccountID], pass: MailRulePass) throws -> MailRuleLocation {
        let unique = Array(Set(accountIDs)).sorted { $0.rawValue < $1.rawValue }
            .prefix(CoreAPIV1.mailRuleRoutesAccountIDsMaxItems)
        guard !unique.isEmpty else { return .device }
        guard case .mailRuleRoutesResult(let result) = try call(.mailRuleRoutes(.init(
            accountIDs: unique.map(\.rawValue), pass: pass == .newMail ? .newMail : .existingMail
        ))) else { throw ReadError.unexpectedResult }
        // A core without the answer (older) or an unknown one (newer) says nothing about where the rules run.
        switch result.location?.route {
        case .device?: return .device
        case CoreAPIV1.MailRuleLocationRoute.node?: return .node
        case .nodeAndDevice?: return .nodeAndDevice
        case CoreAPIV1.MailRuleLocationRoute.none?: return .none(reason: result.location?.reason?.rawValue ?? "checkFailed")
        default: return .none(reason: "checkFailed")
        }
    }

    /// `PreviewRuleOnExisting` (CR-9): what `rule` would do to existing mail now, each account routed by the core.
    /// `nodeAccounts`: Block's existing mail, whose Sync Node accounts' matches go to their Node.
    public func previewRuleOnExisting(_ rule: CoreAPIV1.MailRuleRecord, nodeAccounts: Bool) throws -> MailRuleExistingPreview {
        guard case .previewRuleOnExistingResult(let result) = try call(.previewRuleOnExisting(.init(
            rule: rule, nodeAccounts: nodeAccounts
        ))) else { throw ReadError.unexpectedResult }
        let matches = result.matches.map { match in
            MailRuleExistingMatch(
                messageID: MessageID(match.messageID), accountID: AccountID(match.accountID), subject: match.subject,
                sender: EmailAddress(match.sender),
                actions: Set(match.actions.compactMap { MailRuleAction(rawValue: $0.rawValue) }),
                labelIDs: match.labelIDs
            )
        }
        var counts: [AccountID: MailRuleActionCounts] = [:]
        for count in result.counts {
            counts[AccountID(count.accountID)] = MailRuleActionCounts(
                archiveCount: Int(count.archive), markReadCount: Int(count.markRead), junkCount: Int(count.junk)
            )
        }
        return MailRuleExistingPreview(
            ruleID: result.ruleID, matches: matches, countsByAccount: counts,
            nodeAccountIDs: Set(result.nodeAccountIDs.map { AccountID($0) })
        )
    }

    /// `AutoDoneCandidates` (P5-T1).
    public func autoDoneCandidates(
        triage: CoreAPIV1.TriageContext, limit: Int, accountIDs: [AccountID]?
    ) throws -> [(messageID: MessageID, accountID: AccountID, labelID: String)] {
        guard case .autoDoneCandidatesResult(let result) = try call(.autoDoneCandidates(.init(
            limit: min(max(limit, CoreAPIV1.autoDoneCandidatesLimitMinimum), CoreAPIV1.autoDoneCandidatesLimitMaximum),
            accountIDs: accountIDs?.map(\.rawValue), triage: triage
        ))) else { throw ReadError.unexpectedResult }
        return result.candidates.map { (MessageID($0.messageID), AccountID($0.accountID), $0.labelID) }
    }

    /// `AutoDoneLog`: those of `ids` auto-done before.
    public func autoDoneLogged(_ ids: [MessageID]) throws -> Set<MessageID> {
        guard case .autoDoneLogResult(let result) = try call(.autoDoneLog(.init(messageIDs: ids.map(\.rawValue))))
        else { throw ReadError.unexpectedResult }
        return Set(result.messageIDs.map { MessageID($0) })
    }

    /// `AutoDoneConversation`.
    public func autoDoneConversation(
        _ ids: [MessageID], labelID: String, triage: CoreAPIV1.TriageContext
    ) throws -> CoreAPIV1.AutoDoneConversationResult {
        guard case .autoDoneConversationResult(let result) = try call(.autoDoneConversation(.init(
            labelID: labelID, messageIDs: ids.map(\.rawValue), triage: triage
        ))) else { throw ReadError.unexpectedResult }
        return result
    }

    /// `MessagesInTrashOrSpam`.
    public func messagesInTrashOrSpam(_ ids: [MessageID]) throws -> Set<MessageID> {
        guard case .messagesInTrashOrSpamResult(let result) = try call(.messagesInTrashOrSpam(.init(
            messageIDs: ids.map(\.rawValue)
        ))) else { throw ReadError.unexpectedResult }
        return Set(result.messageIDs.map { MessageID($0) })
    }
}

extension CoreReadMapping {
    package static func label(_ l: CoreAPIV1.LabelRecord) -> MailLabelDefinition {
        MailLabelDefinition(
            id: l.id, title: l.title, description: l.description, isSmartInboxEnabled: l.smartInboxEnabled,
            autoDone: l.autoDone, scope: l.scopeAccountID.map { .account(AccountID($0)) } ?? .allAccounts,
            createdAt: Date(timeIntervalSince1970: l.createdAt), updatedAt: Date(timeIntervalSince1970: l.updatedAt)
        )
    }

    /// A stored assignment; one whose source this build doesn't know, or a rule's without its rule, is refused
    /// as the GRDB read refused it.
    package static func assignment(_ a: CoreAPIV1.LabelAssignmentRow) throws -> MailLabelAssignment {
        let source: MailLabelAssignmentSource
        switch a.sourceKind {
        case "user":
            source = .user
        case "smartInbox":
            source = .smartInbox
        case "rule":
            guard !a.sourceID.isEmpty else {
                throw PlainpostError.validationFailed("A rule-owned label assignment must identify its rule.")
            }
            source = .rule(ruleID: a.sourceID)
        default:
            throw PlainpostError.validationFailed("A label assignment has an unknown source.")
        }
        return MailLabelAssignment(
            messageID: MessageID(a.messageID), labelID: a.labelID, source: source,
            createdAt: Date(timeIntervalSince1970: a.createdAt)
        )
    }

    package static func exclusion(_ x: CoreAPIV1.LabelExclusionRow) -> MailLabelExclusion {
        MailLabelExclusion(messageID: MessageID(x.messageID), labelID: x.labelID, createdAt: Date(timeIntervalSince1970: x.createdAt))
    }

    /// No triage definitions, for a request that doesn't read them.
    package static let noTriage = CoreAPIV1.TriageContext(
        splits: [], overrides: [], smartInboxEnabled: false, accounts: [], returns: [], now: 0, timeZone: "UTC"
    )
}

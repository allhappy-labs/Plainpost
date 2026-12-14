import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// The AI-input requests (core-api-v1 `SmartInboxInputs` … `AutoDraftMarkers`, phase 5 batch P5-r6, decision 12): the
/// core half of the Smart Inbox, Ask Mail and Auto Draft reads `SQLiteMailStore+SmartInboxReads` and `+AutoDrafts`
/// answer through the store's core (`coreReads()`). The store adds the app DB's half (the Smart Inbox policy, the
/// saved Auto Drafts, the accounts) and decides what its caches already cover.
extension CoreReadClient {
    /// `MessagesQuery` with `bodies`: false answers each body as empty (the summary shows its preview) and no HTML.
    /// Read a page at a time (`messagesQueryPages`): 1000 rows a page without bodies, `bodyRowIDsPerRequest` with.
    public func messages(
        _ filter: CoreAPIV1.MessagesFilter, order: CoreAPIV1.MessagesQueryOrder, limit: Int? = nil, bodies: Bool
    ) throws -> [MessageSummary] {
        try messagesQueryPages(
            filter, order: order, limit: limit, bodies: bodies ? nil : false,
            pageSize: bodies ? Self.bodyRowIDsPerRequest : Self.messagesQueryPageLimit
        ).map(CoreReadMapping.summary)
    }

    /// `SmartInboxInputs`: with `messageID` that message (deleted or not); otherwise the live messages of the effective
    /// account `accountID` (nil: every account), sent at or after `since` or undated (nil: any time); by message id.
    /// Read in pages of `smartInboxInputsPerRequest` (by message id, `after`/`limit`): a full recategorize of a large
    /// mailbox in one reply would be over the core's reply bound (reply_too_large).
    func smartInboxInputs(
        accountID: AccountID? = nil, since: Double? = nil, messageID: MessageID? = nil
    ) throws -> [CoreAPIV1.SmartInboxInput] {
        if let messageID {
            guard case .smartInboxInputsResult(let result) = try call(.smartInboxInputs(.init(messageID: messageID.rawValue)))
            else { throw ReadError.unexpectedResult }
            return result.inputs
        }
        let limit = Self.smartInboxInputsPerRequest
        var inputs: [CoreAPIV1.SmartInboxInput] = []
        var after: String?
        while true {
            guard case .smartInboxInputsResult(let page) = try call(.smartInboxInputs(.init(
                accountID: accountID?.rawValue, since: since, after: after, limit: limit
            ))) else { throw ReadError.unexpectedResult }
            inputs += page.inputs
            guard page.inputs.count == limit, let last = page.inputs.last?.message.id else { return inputs }
            after = last
        }
    }

    /// One `SmartInboxInputs` page: each input carries at most 16,384 characters of body and 65,536 of HTML, so a page
    /// stays a few tens of MB at most.
    static let smartInboxInputsPerRequest = 200

    /// `SmartInboxLabelState`: the stored labels among `labelIDs` with their scope, and with `messageID` its excluded
    /// labels and its own Smart Inbox labels.
    func smartInboxLabelState(
        labelIDs: [String], messageID: MessageID? = nil
    ) throws -> CoreAPIV1.SmartInboxLabelStateResult {
        guard case .smartInboxLabelStateResult(let result) = try call(.smartInboxLabelState(.init(
            labelIDs: labelIDs, messageID: messageID?.rawValue
        ))) else { throw ReadError.unexpectedResult }
        return result
    }

    /// `ConversationReference`: the message's stored thread (or `threadID`) and that thread's row.
    func conversationReference(
        messageID: MessageID?, threadID: ThreadID?
    ) throws -> CoreAPIV1.ConversationReferenceResult {
        guard case .conversationReferenceResult(let result) = try call(.conversationReference(.init(
            messageID: messageID?.rawValue, threadID: messageID == nil ? threadID?.rawValue : nil
        ))) else { throw ReadError.unexpectedResult }
        return result
    }

    /// `KnowledgeMailboxes`: the copies' (account, path) pairs (of `accountID`), and copy-less messages' (owner, path).
    func knowledgeMailboxes(accountID: AccountID?) throws -> CoreAPIV1.KnowledgeMailboxesResult {
        guard case .knowledgeMailboxesResult(let result) = try call(.knowledgeMailboxes(.init(
            accountID: accountID?.rawValue
        ))) else { throw ReadError.unexpectedResult }
        return result
    }

    /// `KnowledgeCounts`: how many live messages the selection keeps, by raw smart category.
    func knowledgeCounts(
        _ selection: CoreAPIV1.KnowledgeSelection, accountID: AccountID?
    ) throws -> CoreAPIV1.KnowledgeCountsResult {
        guard case .knowledgeCountsResult(let result) = try call(.knowledgeCounts(.init(
            knowledge: selection, accountID: accountID?.rawValue
        ))) else { throw ReadError.unexpectedResult }
        return result
    }

    /// `AutoDraftCandidates`: live Inbox messages requiring action, sent at or after `since`, with something to read;
    /// newest first.
    func autoDraftCandidates(since: Double) throws -> [MessageID] {
        guard case .autoDraftCandidatesResult(let result) = try call(.autoDraftCandidates(.init(since: since)))
        else { throw ReadError.unexpectedResult }
        return result.messageIDs.map { MessageID($0) }
    }

    /// `AutoDraftFacts`: the stored half of the message's Auto Draft facts; nil when it isn't stored.
    func autoDraftFacts(messageID: MessageID) throws -> CoreAPIV1.AutoDraftMessageFacts? {
        guard case .autoDraftFactsResult(let result) = try call(.autoDraftFacts(.init(messageID: messageID.rawValue)))
        else { throw ReadError.unexpectedResult }
        return result.facts
    }

    /// `AutoDraftMarkers`: the saved drafts whose message is in the Inbox, with the key the list looks each up by.
    func autoDraftMarkers(drafts: [CoreAPIV1.AutoDraftRow]) throws -> [CoreAPIV1.AutoDraftMarker] {
        guard !drafts.isEmpty else { return [] }
        guard case .autoDraftMarkersResult(let result) = try call(.autoDraftMarkers(.init(drafts: drafts)))
        else { throw ReadError.unexpectedResult }
        return result.entries
    }
}

extension CoreReadMapping {
    /// Ask Mail's filter on the wire (core-api-v1 `knowledgeFilter`); the core lowercases the sender.
    package static func knowledgeFilter(_ filter: MailKnowledgeFilter) -> CoreAPIV1.KnowledgeFilter {
        .init(
            unreadOnly: filter.unreadOnly,
            mailbox: CoreAPIV1.KnowledgeFilterMailbox(rawValue: filter.mailbox.rawValue) ?? .any,
            senderContains: filter.senderContains,
            sentAfter: filter.sentAfter?.timeIntervalSince1970,
            sentBefore: filter.sentBefore?.timeIntervalSince1970,
            categories: filter.categories.map(\.rawValue)
        )
    }
}

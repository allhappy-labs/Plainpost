import Foundation

public protocol AccountRepository {
    var accounts: [Account] { get }
}

public protocol MailboxRepository {
    var mailboxes: [Mailbox] { get }
}

public protocol MessageRepository {
    /// Every message with its body. A store that reads through the core reads it in pages, but it is still the whole
    /// mailbox in memory: a caller that walks the mailbox pages it (`forEachWholeMessagePage`), and one that needs only
    /// the headers reads `messagesWithoutBodies`.
    var messages: [MessageSummary] { get }
    /// `messages` without their bodies (each body empty, so it reads as the preview, and no HTML), for a caller that
    /// reads only a count, an id or the headers: a store that reads through the core doesn't ship every body.
    var messagesWithoutBodies: [MessageSummary] { get }
    /// The whole messages (bodies included, deleted ones too) among `ids`, in any order; an id the store doesn't hold
    /// is left out.
    func wholeMessages(ids: [MessageID]) throws -> [MessageSummary]
}

/// How many whole messages a page holds (`forEachWholeMessagePage`): small enough that a page of large bodies stays
/// far under the core's reply bound (core-api-v1 reply_too_large), and its memory with it.
public enum MessagePaging {
    public static let pageSize = 200
}

public extension MessageRepository {
    var messagesWithoutBodies: [MessageSummary] { messages }

    func wholeMessages(ids: [MessageID]) throws -> [MessageSummary] {
        let wanted = Set(ids)
        return messages.filter { wanted.contains($0.id) }
    }

    /// `headers` (rows read without bodies, `messagesWithoutBodies` or a filter of it) read whole, `pageSize` at a time,
    /// each page handed to `body` in `headers`' order: the walk never holds more than a page of bodies, and no read
    /// needs a reply the size of the mailbox. A header whose message is gone by its page is skipped.
    func forEachWholeMessagePage(
        of headers: [MessageSummary], pageSize: Int = MessagePaging.pageSize,
        _ body: ([MessageSummary]) async throws -> Void
    ) async throws {
        for start in stride(from: 0, to: headers.count, by: max(1, pageSize)) {
            try await body(try wholeMessagePage(headers[start ..< min(start + max(1, pageSize), headers.count)]))
        }
    }

    /// `forEachWholeMessagePage` for a synchronous walk.
    func forEachWholeMessagePageSync(
        of headers: [MessageSummary], pageSize: Int = MessagePaging.pageSize,
        _ body: ([MessageSummary]) throws -> Void
    ) throws {
        for start in stride(from: 0, to: headers.count, by: max(1, pageSize)) {
            try body(try wholeMessagePage(headers[start ..< min(start + max(1, pageSize), headers.count)]))
        }
    }

    /// One page of `headers` read whole, in `headers`' order.
    func wholeMessagePage(_ headers: ArraySlice<MessageSummary>) throws -> [MessageSummary] {
        let byID = Dictionary(try wholeMessages(ids: headers.map(\.id)).map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        return headers.compactMap { byID[$0.id] }
    }
}

public protocol MailboxMembershipRepository {
    func membership(for messageID: MessageID) throws -> MailboxMessageMembership
}

public protocol ThreadRepository {
    var threads: [MailThread] { get }
}

public protocol DraftRepository {
    func createDraft(_ draft: Draft, actor: Actor) throws -> Draft
    func recordServerDraft(id: DraftID, uid: Int?, mailboxID: String, actor: Actor) throws -> Draft
}

public protocol SendRequestRepository {
    func requestSend(draftID: DraftID, actor: Actor, reason: String?) throws -> SendRequest
    func sendRequest(id: SendRequestID) throws -> SendRequest
    func cancelSendRequest(id: SendRequestID, actor: Actor) throws -> SendRequest
}

public protocol AuditRepository {
    var auditEntries: [AuditEntry] { get }
    func recentAuditEntries(limit: Int) throws -> [AuditEntry]
}

public extension AuditRepository {
    func recentAuditEntries(limit: Int) throws -> [AuditEntry] {
        Array(auditEntries.suffix(max(0, limit)).reversed())
    }
}

public protocol MessageMetadataRepository {
    func addLabel(_ label: String, to messageID: MessageID, actor: Actor) throws -> MessageSummary
    func removeLabel(_ label: String, from messageID: MessageID, actor: Actor) throws -> MessageSummary
    func recategorize(_ messageID: MessageID, as category: SmartCategory, actor: Actor) throws -> MessageSummary
    func recategorize(_ updates: [MessageCategoryUpdate], actor: Actor) throws
    func markSeen(_ messageID: MessageID, seen: Bool, actor: Actor) throws -> MessageSummary
    func moveMessage(_ messageID: MessageID, toMailboxPath mailboxPath: String, actor: Actor) throws -> MessageSummary
    func markDeleted(_ messageID: MessageID, deleted: Bool, actor: Actor) throws -> MessageSummary
}

public protocol MailRuleRepository: AnyObject, Sendable {
    func mailRules(effectiveFor accountID: AccountID?) throws -> [MailRule]
    func mailRule(id: String) throws -> MailRule?
    func saveMailRule(_ rule: MailRule) throws
    func setMailRuleEnabled(id: String, isEnabled: Bool) throws
    func deleteMailRule(id: String) throws
}

public protocol MailLabelDefinitionRepository: AnyObject, Sendable {
    func mailLabels(effectiveFor accountID: AccountID?) throws -> [MailLabelDefinition]
    func mailLabel(id: String) throws -> MailLabelDefinition?
    func saveMailLabel(_ label: MailLabelDefinition) throws
    func setMailLabelSmartInboxEnabled(id: String, isEnabled: Bool) throws
    func previewMailLabelReclassification(id: String) async throws -> MailLabelReclassificationPreview
    func previewMailLabelDeletion(id: String) throws -> MailLabelDeletionPreview
    func deleteMailLabel(id: String) throws
}

public protocol MessageLabelAssignmentRepository: AnyObject, Sendable {
    func labelAssignments(for messageID: MessageID) throws -> [MailLabelAssignment]
    func labelExclusions(for messageID: MessageID) throws -> [MailLabelExclusion]
    func addUserLabel(labelID: String, to messageID: MessageID, actor: Actor) throws
    func establishUserLabel(labelID: String, on messageID: MessageID, actor: Actor) throws
    func removeUserOrSmartInboxLabel(labelID: String, from messageID: MessageID, actor: Actor) throws
    func replaceRuleLabels(ruleID: String, labelIDs: [String], on messageID: MessageID, actor: Actor) throws
    func replaceSmartInboxLabels(labelIDs: [String], on messageID: MessageID, actor: Actor) throws
}

public protocol MessageLabelActionSnapshotRepository: AnyObject, Sendable {
    func messageLabelActionSnapshot(for messageID: MessageID) async throws -> MessageLabelActionSnapshot
}

public protocol SmartInboxLabelRepository: AnyObject, Sendable {
    func smartInboxClassificationInputs(scope: MailLabelScope?) throws -> [SmartInboxClassificationInput]
    func smartInboxLabelCatalogSnapshot() throws -> MailLabelCatalogSnapshot
    func previewMailLabelReclassification(id: String) async throws -> MailLabelReclassificationPreview
}

public struct MessageCategoryUpdate: Equatable, Sendable {
    public let messageID: MessageID
    public let category: SmartCategory

    public init(messageID: MessageID, category: SmartCategory) {
        self.messageID = messageID
        self.category = category
    }
}

public extension MessageMetadataRepository {
    func recategorize(_ updates: [MessageCategoryUpdate], actor: Actor) throws {
        for update in updates {
            _ = try recategorize(update.messageID, as: update.category, actor: actor)
        }
    }
}

public protocol ApprovalSendStore: AnyObject {
    func draft(id: DraftID) throws -> Draft
    func sendRequest(id: SendRequestID) throws -> SendRequest
    func claimSendRequestForDelivery(
        id: SendRequestID,
        currentDraftHash: String,
        actor: Actor
    ) throws -> SendRequest
    func updateSendRequest(
        id: SendRequestID,
        status: SendRequestStatus,
        approvedBy: String?,
        approvedDraftHash: String?
    ) throws -> SendRequest
}

public protocol SentMailRecordingStore: AnyObject {
    func recordSentMessage(draft: Draft, requestID: SendRequestID, actor: Actor) throws -> MessageSummary
    func recordDirectSentMessage(draft: Draft, actor: Actor) throws -> MessageSummary
}

public protocol SendWarningRecordingStore: AnyObject {
    func recordSendWarning(requestID: SendRequestID, action: String, actor: Actor)
}

public enum MailTranslationCacheSaveResult: Equatable, Sendable {
    case saved
    case sourceChanged
}

public protocol MailTranslationCacheRepository: AnyObject {
    func cachedTranslation(
        messageID: MessageID,
        targetLanguageID: String
    ) throws -> CachedMessageTranslation?
    func compareAndSaveCachedTranslation(
        _ translation: CachedMessageTranslation,
        expectedSourceFingerprint: String
    ) throws -> MailTranslationCacheSaveResult
    func compareAndSaveCachedTranslation(
        _ translation: CachedMessageTranslation,
        expectedSourceFingerprint: String,
        expectedDirectSourceGeneration: Int64
    ) throws -> MailTranslationCacheSaveResult
}

public extension MailTranslationCacheRepository {
    func compareAndSaveCachedTranslation(
        _ translation: CachedMessageTranslation,
        expectedSourceFingerprint _: String,
        expectedDirectSourceGeneration _: Int64
    ) throws -> MailTranslationCacheSaveResult {
        throw PlainpostError.permissionDenied("This store cannot fence an AI translation against a Direct source change.")
    }
}

public protocol LocalAIStore: AnyObject, AccountRepository, MailboxRepository, MessageRepository, MailTranslationCacheRepository {
    /// Whether the message stays out of prompts: every copy of it is in Trash or Spam.
    func isExcludedFromPrompts(_ id: MessageID) -> Bool
    /// One message by ID. `messages` reads the whole mailbox, so a lookup of one message
    /// asks for it by ID rather than scanning `messages`.
    func message(id: MessageID) -> MessageSummary?
    var threads: [MailThread] { get }
    func draft(id: DraftID) throws -> Draft
    func createDraft(_ draft: Draft, actor: Actor) throws -> Draft
    func createAIDraft(_ draft: Draft, actor: Actor, expectedDirectSourceGeneration: Int64) throws -> Draft
    func recordServerDraft(id: DraftID, uid: Int?, mailboxID: String, actor: Actor) throws -> Draft
}

public extension LocalAIStore {
    func isExcludedFromPrompts(_ id: MessageID) -> Bool { false }

    func message(id: MessageID) -> MessageSummary? { (try? wholeMessages(ids: [id]))?.first }

    /// The whole messages whose headers `isIncluded` picks (it sees no body), by `messagesWithoutBodies`' order:
    /// a lookup of a message or a conversation that never reads every body.
    func wholeMessages(where isIncluded: (MessageSummary) -> Bool) throws -> [MessageSummary] {
        try wholeMessagePage(messagesWithoutBodies.filter(isIncluded)[...])
    }

    func createAIDraft(_ draft: Draft, actor: Actor, expectedDirectSourceGeneration _: Int64) throws -> Draft {
        throw PlainpostError.permissionDenied("This store cannot fence an AI draft against a Direct source change.")
    }
}

public struct DurableOperationArtifact: Equatable, Codable, Sendable {
    public let id: String
    public let kind: String
    public let recordID: String
    public let payloadJSON: String
    public let createdAt: Date

    public init(id: String, kind: String, recordID: String, payloadJSON: String, createdAt: Date = Date()) {
        self.id = id
        self.kind = kind
        self.recordID = recordID
        self.payloadJSON = payloadJSON
        self.createdAt = createdAt
    }
}

public protocol DurableOperationArtifactRepository: AnyObject {
    func saveDurableOperationArtifact(
        _ artifact: DurableOperationArtifact,
        forJobID jobID: String
    ) throws
    func durableOperationArtifact(id: String) throws -> DurableOperationArtifact
}

import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// Mail actions, drafts, the outbox and the AI writes through the core (phase 4 plan, P4-d2): the core's
/// Direct mailbox actions (`DirectMailboxActionService`'s semantics), `SaveDraft`/`DeleteDraft`/`RenderDraft`,
/// `SendDraft` with the DirectSendIntent states and Sent copy, approved delivery and deny, and the AI results the
/// list shows (`SetClassification`, `SetAILabels`, `MarkAutoDone`); P4-d3 adds a draft's send request
/// (`RequestSend`) and its server copy (`SyncDraftToServer`). A refusal throws
/// `CoreError.failed(code:message:)`: `mail_refused` carries the text to show the user.
///
/// They're written over `PlainpostCoreClient` (P4-f2), so they reach the in-process core and, from the Mac app,
/// the service's writer core over XPC alike.
extension PlainpostCoreClient {
    /// One inbox action (`MailboxAction`). Read and unread answer once written locally; the rest once the server
    /// confirmed.
    public func mailboxAction(_ request: CoreAPIV1.MailboxAction) async throws -> CoreAPIV1.MailboxActionResult {
        let result = try await coreSubmit(.mailboxAction(request))
        guard case .mailboxActionResult(let answer) = result else { throw PlainpostCore.unexpected(result) }
        return answer
    }

    /// One inbox action store first (client-runtime A4/A5): `request` names `operationID` (and its undo window and
    /// title), so the router journals it and shows it in one write, and it leaves once its window is over. Answers
    /// the journal row's dispatch (`notBefore` while the window is open, `undoEntryID` with a title).
    public func mailIntent(_ request: CoreAPIV1.MailboxAction) async throws -> CoreAPIV1.MailIntentDispatch {
        let result = try await coreSubmit(.mailboxAction(request))
        guard case .mailIntentDispatch(let dispatch) = result else { throw PlainpostCore.unexpected(result) }
        return dispatch
    }

    /// Undoes an open undo entry as `actor`, whoever pressed Undo (the core decides each inverse as that actor): each
    /// change still in its window is cancelled, each that left is inverted.
    public func undo(entryID: String, actor: CoreAPIV1.ActionActor) async throws -> CoreAPIV1.UndoResult {
        let result = try await coreSubmit(.undo(.init(entryID: entryID, actor: actor)))
        guard case .undoResult(let undone) = result else { throw PlainpostCore.unexpected(result) }
        return undone
    }

    /// Cancels a change that hasn't begun leaving (`not_cancellable` otherwise).
    public func cancelMailIntent(operationID: String) async throws -> CoreAPIV1.MailIntentDispatch {
        let result = try await coreSubmit(.cancelMailIntent(.init(operationID: operationID)))
        guard case .mailIntentDispatch(let dispatch) = result else { throw PlainpostCore.unexpected(result) }
        return dispatch
    }

    /// Adds or removes a user label (local only for a Direct account).
    public func setMessageLabel(messageID: String, labelID: String, add: Bool) throws {
        let result = try coreCall(.setMessageLabel(.init(messageID: messageID, labelID: labelID, add: add)))
        guard case .accepted = result else { throw PlainpostCore.unexpected(result) }
    }

    /// Saves a draft; with `expectedHash` only over the draft with that content hash. Answers the saved hash.
    @discardableResult
    public func saveDraft(_ draft: Draft, expectedHash: String? = nil) throws -> String {
        let result = try coreCall(.saveDraft(.init(draft: PlainpostCore.record(draft), expectedHash: expectedHash)))
        guard case .draftSaved(let saved) = result else { throw PlainpostCore.unexpected(result) }
        return saved.contentHash
    }

    /// Saves a draft with its revision checks (#37): `baseRevision` the stored draft must be at (else
    /// `DraftRevisionConflict` local), `serverBase` keep my version after a server or Node conflict (the draft's next
    /// server save replaces the version at it). Answers the saved hash and revision.
    @discardableResult
    public func saveDraft(
        _ draft: Draft, expectedHash: String? = nil, baseRevision: Int64?, serverBase: Int64? = nil
    ) throws -> CoreAPIV1.DraftSaved {
        let result = try coreCall(.saveDraft(.init(
            draft: PlainpostCore.record(draft), expectedHash: expectedHash,
            baseRevision: baseRevision.map { Int($0) }, serverBase: serverBase.map { Int($0) })))
        guard case .draftSaved(let saved) = result else { throw PlainpostCore.unexpected(result) }
        return saved
    }

    /// Keep my version after a `DraftRevisionConflict` (server or node): saves `draft` (the composer's version) with
    /// its base at `current`, so its next server save (`syncDraftToServer`, a Node save) replaces that version, and
    /// only that one. Answers the saved draft's hash and revision.
    @discardableResult
    public func keepMyDraftVersion(_ draft: Draft, over current: Int64) throws -> CoreAPIV1.DraftSaved {
        try saveDraft(draft, baseRevision: nil, serverBase: current)
    }

    /// Deletes a draft (`not_found`, `draft_conflict`).
    public func deleteDraft(_ draftID: DraftID, expectedHash: String? = nil) throws {
        let result = try coreCall(.deleteDraft(.init(draftID: draftID.rawValue, expectedHash: expectedHash)))
        guard case .accepted = result else { throw PlainpostCore.unexpected(result) }
    }

    /// The message a draft sends as (DraftRenderer in the core): pure, for synchronous callers.
    public func renderDraft(_ draft: Draft, dateHeader: String? = nil) throws -> CoreAPIV1.RenderedDraft {
        let result = try coreCall(.renderDraft(.init(draft: PlainpostCore.record(draft), dateHeader: dateHeader)))
        guard case .renderedDraft(let rendered) = result else { throw PlainpostCore.unexpected(result) }
        return rendered
    }

    /// Sends a stored draft directly. `send_uncertain` means it may have gone out and won't be sent again;
    /// `already_submitted` that this (draft, hash) was submitted before.
    public func sendDraft(_ request: CoreAPIV1.SendDraft) async throws -> CoreAPIV1.DraftSent {
        let result = try await coreSubmit(.sendDraft(request))
        guard case .draftSent(let sent) = result else { throw PlainpostCore.unexpected(result) }
        return sent
    }

    /// Delivers an approved send request (the approved-delivery job).
    public func deliverApprovedSend(_ request: CoreAPIV1.DeliverApprovedSend) async throws -> CoreAPIV1.DraftSent {
        let result = try await coreSubmit(.deliverApprovedSend(request))
        guard case .draftSent(let sent) = result else { throw PlainpostCore.unexpected(result) }
        return sent
    }

    /// Denies a pending send request (the deny-send job).
    public func denySend(requestID: String, actorID: String) throws {
        let result = try coreCall(.denySend(.init(requestID: requestID, actorID: actorID)))
        guard case .accepted = result else { throw PlainpostCore.unexpected(result) }
    }

    /// Cancels a pending send request (`SQLiteMailStore.cancelSendRequest`, P4-f2); the audit row is the host's.
    public func cancelSendRequest(requestID: String, actorID: String) throws {
        let result = try coreCall(.cancelSendRequest(.init(requestID: requestID, actorID: actorID)))
        guard case .accepted = result else { throw PlainpostCore.unexpected(result) }
    }

    /// Claims a routed approved send (a Sync Node account's, P4-f3): the request becomes sending under
    /// `deliveryOperationID`. The approval policy and the audit rows are the host's.
    public func claimRoutedSend(requestID: String, actorID: String, currentDraftHash: String, deliveryOperationID: String) throws {
        let result = try coreCall(.claimRoutedSend(.init(
            requestID: requestID, actorID: actorID, currentDraftHash: currentDraftHash, deliveryOperationID: deliveryOperationID
        )))
        guard case .routedSendTransitioned = result else { throw PlainpostCore.unexpected(result) }
    }

    /// Settles a routed approved send's request (P4-f3); answers whether it moved.
    public func settleRoutedSend(
        requestID: String, status: CoreAPIV1.SettleRoutedSendStatus, deliveryOperationID: String?
    ) throws -> Bool {
        let result = try coreCall(.settleRoutedSend(.init(
            requestID: requestID, status: status, deliveryOperationID: deliveryOperationID
        )))
        guard case .routedSendTransitioned(let moved) = result else { throw PlainpostCore.unexpected(result) }
        return moved.changed
    }

    /// A Smart Inbox classification; with `priority` the enriched columns too. Answers whether it applied.
    @discardableResult
    public func setClassification(
        messageID: MessageID, category: String, priority: String? = nil, requiresAction: Bool? = nil, confidence: Double? = nil
    ) throws -> Bool {
        let result = try coreCall(.setClassification(.init(
            messageID: messageID.rawValue, category: category, priority: priority, requiresAction: requiresAction, confidence: confidence)))
        guard case .aiWriteResult(let written) = result else { throw PlainpostCore.unexpected(result) }
        return written.applied
    }

    /// Many Smart Inbox classifications in one transaction (`SetClassifications`, at most 500); answers the applied
    /// message IDs.
    @discardableResult
    public func setClassifications(_ items: [CoreAPIV1.ClassificationItem]) throws -> [MessageID] {
        guard !items.isEmpty else { return [] }
        let result = try coreCall(.setClassifications(.init(items: items)))
        guard case .setClassificationsResult(let written) = result else { throw PlainpostCore.unexpected(result) }
        return written.appliedMessageIDs.map { MessageID($0) }
    }

    /// Replaces a message's Smart Inbox labels; answers the label IDs kept.
    @discardableResult
    public func setAILabels(messageID: MessageID, labelIDs: [String]) throws -> [String] {
        let result = try coreCall(.setAILabels(.init(messageID: messageID.rawValue, labelIDs: labelIDs)))
        guard case .aiWriteResult(let written) = result else { throw PlainpostCore.unexpected(result) }
        return written.labelIDs ?? []
    }

    /// Logs an Auto Done after its archive succeeded; false when it was already logged.
    @discardableResult
    public func markAutoDone(messageID: MessageID, labelID: String, accountID: AccountID) throws -> Bool {
        let result = try coreCall(.markAutoDone(.init(messageID: messageID.rawValue, labelID: labelID, accountID: accountID.rawValue)))
        guard case .aiWriteResult(let written) = result else { throw PlainpostCore.unexpected(result) }
        return written.applied
    }

    // P4-f1b: labels and rules.

    /// `MailLabelWrite`: label and rule-label writes into the moved tables, in one core transaction.
    public func mailLabelWrite(_ ops: [CoreAPIV1.MailLabelOp]) throws {
        let result = try coreCall(.mailLabelWrite(.init(ops: ops)))
        guard case .accepted = result else { throw PlainpostCore.unexpected(result) }
    }

    /// `RecordRuleActions`: a message's held rule actions and the core jobs that carry them out.
    public func recordRuleActions(_ request: CoreAPIV1.RecordRuleActions) throws -> CoreAPIV1.RuleActionsRecorded {
        let result = try coreCall(.recordRuleActions(request))
        guard case .ruleActionsRecorded(let recorded) = result else { throw PlainpostCore.unexpected(result) }
        return recorded
    }

    // P4-d3: send requests and server drafts.

    /// A draft's send request (`SQLiteMailStore.requestSend`; with `idempotencyKey`, the browser reply's
    /// authorization): the pending request `SendRequestPolicy` makes, or the earlier delivery the key names as
    /// `receipt` (then nothing was written). Deliver a request with no receipt by `deliverApprovedSend` under the
    /// same key. The audit row stays the caller's.
    public func requestSend(
        draftID: DraftID, actor: Actor, reason: String?, expectedHash: String? = nil,
        idempotencyKey: String? = nil, requiredDraftIDPrefix: String? = nil
    ) throws -> CoreAPIV1.SendRequested {
        let kind: CoreAPIV1.SendActorKind = switch actor.kind {
        case .user: .user
        case .cli: .cli
        case .mcpAgent: .mcpAgent
        case .system: .system
        }
        let result = try coreCall(.requestSend(.init(
            draftID: draftID.rawValue, expectedHash: expectedHash,
            actor: .init(id: actor.id, kind: kind, requestSend: actor.permissions.requestSend),
            reason: reason, idempotencyKey: idempotencyKey, requiredDraftIDPrefix: requiredDraftIDPrefix)))
        guard case .sendRequested(let requested) = result else { throw PlainpostCore.unexpected(result) }
        return requested
    }

    /// Saves a stored draft to the account's server Drafts folder (`syncDraftToServer`); the copy it replaces,
    /// and later the copy of a sent or deleted draft, is erased from the server by the core.
    public func syncDraftToServer(_ draftID: DraftID, mailbox: String? = nil) async throws -> CoreAPIV1.DraftServerSynced {
        let result = try await coreSubmit(.syncDraftToServer(.init(draftID: draftID.rawValue, mailbox: mailbox)))
        guard case .draftServerSynced(let synced) = result else { throw PlainpostCore.unexpected(result) }
        return synced
    }
}

extension PlainpostCore {
    /// A Draft as core-api-v1 carries it: member for member, dates as seconds since 2001 (Foundation's default
    /// Codable encoding, which drafts.payload_json keeps).
    public nonisolated static func record(_ draft: Draft) -> CoreAPIV1.DraftRecord {
        CoreAPIV1.DraftRecord(
            id: draft.id.rawValue, accountID: draft.accountID.rawValue, from: draft.from.rawValue,
            to: draft.to.map(\.rawValue), cc: draft.cc.map(\.rawValue), bcc: draft.bcc.map(\.rawValue),
            subject: draft.subject, bodyPlain: draft.bodyPlain, bodyMarkdown: draft.bodyMarkdown,
            createdBy: draft.createdBy, aiGenerated: draft.aiGenerated, sourceThreadID: draft.sourceThreadID?.rawValue,
            inReplyTo: draft.inReplyTo, references: draft.references.isEmpty ? nil : draft.references,
            attachments: draft.attachments.map {
                CoreAPIV1.DraftAttachment(id: $0.id, filename: $0.filename, mimeType: $0.mimeType, data: $0.data.base64EncodedString())
            },
            serverDraftUID: draft.serverDraftUID, serverDraftMailboxID: draft.serverDraftMailboxID,
            scheduledSendAt: draft.scheduledSendAt?.timeIntervalSinceReferenceDate,
            followUpAt: draft.followUpAt?.timeIntervalSinceReferenceDate, followUpAlerts: draft.followUpAlerts,
            recipientNames: draft.recipientNames.isEmpty ? nil : draft.recipientNames.sorted { $0.key < $1.key }.map {
                CoreAPIV1.DraftRecipientName(address: $0.key, name: $0.value)
            },
            repliesToAll: draft.repliesToAll ? true : nil)
    }
}

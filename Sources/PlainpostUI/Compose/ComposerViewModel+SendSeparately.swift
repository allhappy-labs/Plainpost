import Foundation
import PlainpostCore

/// Send Separately: one message per To/Cc recipient instead of one message everyone sees.
///
/// The composer's own draft becomes message 1 (To: the first recipient, Bcc as composed); every
/// other recipient gets a new draft session and a draft of its own (To: that recipient, no Cc or
/// Bcc). All of them go behind one Undo window (`ComposerSendScheduling.schedule(drafts:…)`),
/// and the composer is left on its own draft, so an Undo restores it with every recipient and
/// discards the extra drafts.
extension ComposerViewModel {
    /// The To and Cc recipients, each once (by address, ignoring case), in the order written,
    /// a named one as `Name <address>` so its own message names it too.
    var separateRecipients: [String] {
        var seen = Set<String>()
        return (RecipientTokenModel.listEntries(to) + RecipientTokenModel.listEntries(cc))
            .filter { seen.insert($0.address.lowercased()).inserted }
            .map(\.entryText)
    }

    /// The bare address of `recipient` ("Ada <ada@x.test>" is "ada@x.test"), lowercased.
    private static func addressKey(_ recipient: String) -> String {
        if let open = recipient.lastIndex(of: "<"), let close = recipient.lastIndex(of: ">"), open < close {
            return recipient[recipient.index(after: open)..<close].trimmingCharacters(in: .whitespaces).lowercased()
        }
        return recipient.lowercased()
    }

    /// Message 1's Bcc: `bcc` without anyone who gets a To message of their own, so nobody
    /// receives the message twice.
    static func bcc(_ bcc: String, without recipients: [String]) -> String {
        let addressed = Set(recipients.map(addressKey))
        return RecipientTokenModel.listEntries(bcc)
            .filter { !addressed.contains(addressKey($0.address)) }
            .map(\.entryText)
            .joined(separator: ", ")
    }

    /// Whether this composer's drafts can start new draft sessions: Send Separately needs one
    /// draft per recipient. A plain `ComposerHandling` can't, so the action is unavailable.
    var supportsSeparateDrafts: Bool {
        asyncComposer != nil || composer is any ComposerDraftSessionHandling
    }

    /// Send Separately is offered: the message could be sent, it has more than one To/Cc
    /// recipient, and its drafts can be split.
    public var canSendSeparately: Bool {
        canSend && heldScheduledSend == nil && supportsSeparateDrafts && separateRecipients.count > 1
    }

    /// Sends one message per To/Cc recipient behind one Undo window ("Sending 4 messages").
    /// True once scheduled. When a draft can't be saved, the drafts already made are discarded,
    /// nothing is scheduled, and the status says so.
    @discardableResult
    public func sendSeparately() async -> Bool {
        guard canSendSeparately else { return false }
        refreshSchedulingAvailability()
        isWorking = true
        isSendInFlight = true
        defer {
            isWorking = false
            isSendInFlight = false
        }
        await settleAutosave()
        let sentRevision = editRevision
        guard !sendScheduler.isSendPending else {
            statusMessage = "A send is already pending"
            statusKind = .warning
            return false
        }
        let recipients = separateRecipients
        let composed = input
        var drafts: [Draft] = []
        do {
            let firstBcc = Self.bcc(composed.bcc, without: recipients)
            drafts.append(try await saveFanOutDraft(composed.addressed(to: recipients[0], bcc: firstBcc)))
            lastDraftID = drafts[0].id.rawValue
            for recipient in recipients.dropFirst() {
                beginFanOutSession()
                drafts.append(try await saveFanOutDraft(composed.addressed(to: recipient, bcc: "")))
            }
            restoreFanOutSession(drafts[0].id.rawValue)
            // A handler whose sessions don't make new drafts would send one message N times.
            guard Set(drafts.map(\.id)).count == drafts.count else {
                throw PlainpostError.validationFailed(Self.sendSeparatelyUnavailableStatus)
            }
        } catch {
            await undoFanOut(drafts, composed: composed)
            if case let PlainpostError.validationFailed(message) = error {
                statusMessage = message
                statusKind = .error
            } else {
                statusMessage = Self.sendSeparatelyFailedStatus
                statusKind = .error
            }
            return false
        }
        let composedSnapshot = restorationSnapshot
        let snapshot = composedSnapshot.withFanOut(drafts.dropFirst().map(\.id.rawValue))
        guard sendScheduler.schedule(drafts: drafts, restoring: snapshot, doneTarget: sendAndDoneTarget) else {
            await undoFanOut(drafts, composed: composed)
            statusMessage = "A send is already pending"
            statusKind = .warning
            return false
        }
        isSendScheduled = true
        // Every copy is on its way out, not only the one `lastDraftID` names.
        ComposeDraftEvents.postEnded(drafts.map(\.id.rawValue), by: self)
        statusMessage = "Sending \(drafts.count) messages in \(UndoSendCoordinator.undoWindowSeconds)s"
        if followUpAt != nil, case let .unavailable(reason) = followUpAvailability {
            statusMessage = "Sending \(drafts.count) messages in \(UndoSendCoordinator.undoWindowSeconds)s. The reminder wasn't set: \(reason)"
            statusKind = .warning
        }
        aiBodyUndo = nil
        settleUnsavedChanges(sentRevision)
        return true
    }

    /// Send goes out as Send Separately: a restored Send Separately (undone, or partly failed)
    /// that still has more than one recipient. The Send button says so.
    public var sendsAsSeparateMessages: Bool {
        prefersSendingSeparately && heldScheduledSend == nil && canSendSeparately
    }

    /// Send as one message after all: the restored Send Separately's choice is dropped.
    public func sendAsOneMessage() {
        prefersSendingSeparately = false
    }

    static let sendSeparatelyFailedStatus = "The separate messages couldn't be saved, so nothing was sent. Try again."
    static let sendSeparatelyUnavailableStatus = "This account can't send separate messages."
    static let fanOutDiscardFailedStatus = "A copy of this message couldn't be removed from Drafts. Delete it there."

    private func saveFanOutDraft(_ input: ComposerDraftInput) async throws -> Draft {
        try await writeDraft(input)
    }

    private func beginFanOutSession() {
        asyncComposer?.beginNewDraftSession()
        (composer as? any ComposerDraftSessionHandling)?.beginNewDraftSession()
    }

    private func restoreFanOutSession(_ draftID: String) {
        restoreHandlerSession(draftID: draftID)
    }

    /// Nothing went: the extra drafts are discarded and the composer's own draft is saved back
    /// with every recipient, so Drafts matches what the composer shows.
    private func undoFanOut(_ drafts: [Draft], composed: ComposerDraftInput) async {
        guard let first = drafts.first else { return }
        let firstID = first.id.rawValue
        var failedDiscard = false
        for draft in drafts.dropFirst() where draft.id != first.id {
            do {
                try await discardFanOutDraft(draft.id.rawValue)
            } catch {
                failedDiscard = true
            }
        }
        restoreFanOutSession(firstID)
        lastDraftID = firstID
        if (try? await saveFanOutDraft(composed)) != nil {
            lastSavedInput = composed
        }
        if failedDiscard { statusMessage = Self.fanOutDiscardFailedStatus; statusKind = .error }
    }

    private func discardFanOutDraft(_ draftID: String) async throws {
        guard asyncComposer != nil || composer is any ComposerDraftSessionHandling else { return }
        try await deleteSavedDraft(draftID)
    }

    /// Restoring an undone or failed Send Separately: the extra drafts go. The composer stays
    /// on `draftID`, whatever a handler's discard does to its session.
    func discardFanOutDrafts(_ draftIDs: [String], keeping draftID: String?) {
        let ids = draftIDs.filter { $0 != draftID }
        guard !ids.isEmpty else { return }
        if asyncComposer == nil, let session = composer as? any ComposerDraftSessionHandling {
            var failed = false
            for id in ids {
                do { try session.discardDraft(draftID: id) } catch { failed = true }
            }
            if let draftID { session.restoreDraftSession(draftID: draftID, revision: draftRevisionReader?(draftID)) }
            if failed { statusMessage = Self.fanOutDiscardFailedStatus; statusKind = .error }
            return
        }
        guard let asyncComposer else { return }
        let generation = draftGeneration
        let revisionReader = draftRevisionReader
        fanOutDiscard = Task { [weak self] in
            var failed = false
            for id in ids {
                do { try await asyncComposer.discardDraft(draftID: id) } catch { failed = true }
            }
            guard let self, generation == draftGeneration else { return }
            if let draftID { asyncComposer.restoreDraftSession(draftID: draftID, revision: revisionReader?(draftID)) }
            if failed { statusMessage = Self.fanOutDiscardFailedStatus; statusKind = .error }
        }
    }
}

extension ComposerDraftInput {
    /// The same message for other recipients: To `to`, no Cc, Bcc `bcc`.
    func addressed(to recipient: String, bcc: String) -> ComposerDraftInput {
        ComposerDraftInput(
            to: recipient, cc: "", bcc: bcc, subject: subject, bodyPlain: bodyPlain, bodyMarkdown: bodyMarkdown,
            sourceThreadID: sourceThreadID, inReplyTo: inReplyTo, references: references, attachments: attachments,
            scheduledSendAt: scheduledSendAt, followUpAt: followUpAt, followUpAlerts: followUpAlerts,
            aiGenerated: aiGenerated
        )
    }
}

extension ComposerRestoreSnapshot {
    func withFanOut(_ draftIDs: [String]) -> ComposerRestoreSnapshot {
        ComposerRestoreSnapshot(
            to: to, cc: cc, bcc: bcc, subject: subject, bodyMarkdown: bodyMarkdown, attachments: attachments,
            presentationMode: presentationMode, replyContext: replyContext,
            includesQuotedHistory: includesQuotedHistory, draftID: draftID, fromAccountID: fromAccountID,
            fanOutDraftIDs: draftIDs.isEmpty ? nil : draftIDs, sendsSeparately: true,
            forwardSourceMessageID: forwardSourceMessageID,
            signatureID: signatureID, signatureWasChosen: signatureWasChosen,
            followUpAt: followUpAt, followUpAlerts: followUpAlerts, aiGenerated: aiGenerated
        )
    }
}

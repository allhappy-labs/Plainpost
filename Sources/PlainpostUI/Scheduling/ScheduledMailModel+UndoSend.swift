import Foundation
import PlainpostCore

/// Undo Send on the Sync Node: an account that follows a reachable Node (Send Later is
/// available for it) hands its Send to the Node's scheduler, due when the 5-second window
/// ends, so the message goes out even if the app is closed. A Direct account, or one in
/// fallback, sends from the app as before.
///
/// This device's copy is held out of Drafts (`scheduledSendAt`) before anything reaches the
/// Node, so a relaunch in the middle never shows it as an unsent draft: the Scheduled
/// mailbox's reconcile settles it from the Node's job like any Send Later. Each answer here
/// settles it too: back in Drafts when it won't be sent, gone once sent.
extension ScheduledMailModel: UndoSendNodeHandoff {
    public func takesSend(of draft: Draft) -> Bool {
        availability(.scheduledSend, for: draft.accountID) == .available
    }

    public func handOff(_ draft: Draft, dueAt: Date) async -> UndoSendNodeHandoffResult {
        handingOff.insert(draft.id)
        defer { handingOff.remove(draft.id) }
        try? localDrafts.save(draft.scheduling(sendAt: dueAt, followUpAt: draft.followUpAt, followUpAlerts: draft.followUpAlerts))
        let result = await service.handOffUndoSend(
            draft, at: dueAt, withReminder: availability(.followUp, for: draft.accountID) == .available,
            onNode: { takesSend(of: draft) })
        if result == .notTaken { returnToDrafts(draft.id) }
        return result
    }

    public func cancel(_ job: UndoSendNodeJob) async -> UndoSendNodeCancel {
        let answer = await service.cancelUndoSend(job)
        switch answer {
        // One that may have gone is back in Drafts too, where the Undo Send snackbar's warning
        // keeps it from being sent again blindly.
        case .cancelled, .notSent, .mayHaveBeenSent: returnToDrafts(job.draftID)
        case .alreadySending, .unknown: break
        }
        return answer
    }

    public func state(of job: UndoSendNodeJob) async -> UndoSendNodeState {
        let state = await service.undoSendState(job)
        switch state {
        case .sent:
            if let copy = localDrafts.draft(job.draftID) { try? localDrafts.discard(copy) }
        case .notSent, .uncertain:
            // An uncertain one is back in Drafts too, where the Undo Send snackbar's warning
            // keeps it from being sent again blindly.
            returnToDrafts(job.draftID)
        case .waiting, .unknown:
            break
        }
        return state
    }
}

import Foundation
import PlainpostCore

/// Why a draft is in Drafts after a Send: its row says so, so a message that didn't go out is
/// never only a passing snackbar. Opening the draft is how it's fixed and sent again.
public enum DraftSendProblem: Equatable, Sendable {
    /// The send failed and provably never left (or the scheduled send failed on the Node);
    /// `reason` when the Node gave one.
    case notSent(reason: String?)
    /// The send's outcome is unknown: it may have gone out.
    case mayHaveBeenSent

    public var title: String {
        switch self {
        case .notSent: "Not sent"
        case .mayHaveBeenSent: "May have been sent"
        }
    }

    /// Only a send a pause held goes again from its row. Send Now sends this device's copy, and
    /// an upload with no base revision may replace what another device saved, so "changed on
    /// another device" is opened and sent from there; so is anything that would fail again as
    /// it is. One that may have gone is opened and checked first.
    public var offersSendNow: Bool {
        self == .notSent(reason: ScheduledSendService.heldSendReason)
    }

    public var detail: String {
        switch self {
        case let .notSent(reason?): reason
        case .notSent(nil): "Open it to send it again."
        case .mayHaveBeenSent: "Check Sent before sending it again."
        }
    }

    /// What a draft's newest Send through the mail intent journal came to, when it was last
    /// written: one that ended without going out (or unknown) marks the draft; any other
    /// leaves no mark. An edit since doesn't clear the mark (the message still hasn't gone
    /// out); a later Send does, being the newest.
    static func outcome(of latestSend: MailIntentRecord) -> DraftSendOutcome? {
        guard latestSend.kind == .send else { return nil }
        let problem: DraftSendProblem? = switch latestSend.state {
        case .failed: .notSent(reason: nil)
        case .unconfirmed, .unconfirmedAfterRemoval: .mayHaveBeenSent
        case .pending, .dispatching, .admitted, .confirmed, .uncertain: nil
        }
        return DraftSendOutcome(problem: problem, at: latestSend.updatedAt)
    }
}

/// What one source (the journal, or the Node's scheduled sends) knows of a draft's newest
/// Send, and when.
public struct DraftSendOutcome: Equatable, Sendable {
    /// Nil: that Send is waiting, went out, or was taken back.
    public let problem: DraftSendProblem?
    public let at: Date

    /// The newer of two sources' outcomes wins. At the same time, one that may have been sent
    /// wins: it is never hidden behind a "Not sent" that would invite a second send.
    static func newest(_ lhs: Self?, _ rhs: Self?) -> Self? {
        guard let lhs else { return rhs }
        guard let rhs else { return lhs }
        if lhs.at != rhs.at { return lhs.at > rhs.at ? lhs : rhs }
        return rhs.problem == .mayHaveBeenSent ? rhs : lhs
    }
}

import Foundation

public enum NodeScheduledJobKind: String, Codable, Sendable { case scheduledSend = "scheduled_send", followUp = "follow_up", snoozeReturn = "snooze_return", bulkMail = "bulk_mail" }

public struct NodeScheduledJob: Equatable, Codable, Sendable {
    public let jobID: String
    public let kind: NodeScheduledJobKind
    public let dueAt: Date
    public let payload: Data
    public let state: String          // scheduled | running | done | failed | cancelled
    public let lateBySeconds: Int?
    public let lastError: String?

    public init(jobID: String, kind: NodeScheduledJobKind, dueAt: Date, payload: Data, state: String, lateBySeconds: Int?, lastError: String?) {
        self.jobID = jobID; self.kind = kind; self.dueAt = dueAt; self.payload = payload; self.state = state; self.lateBySeconds = lateBySeconds; self.lastError = lastError
    }
}

/// What a direct Node read or a bulk job refused (held drafts, `bulk_mail`; routed scheduling answers
/// `ScheduledMailError` from the core's outcome instead).
public enum NodeSchedulingError: Error, Equatable, Sendable {
    /// The account is Direct; scheduling is a Sync Node feature (spec D1).
    case notNodeBacked
    /// The account is in fallback or the Node didn't answer; nothing was queued (spec D3).
    case nodeUnreachable
    /// The Node refused the change (job already running or finished, unknown kind).
    case rejected
    /// A hosted Node's sending cap refused it (problem reason `sending_limit_reached`): as many
    /// scheduled sends today as it allows. Nothing was queued.
    case sendingLimitReached
    /// A hosted Node is paused or suspended (problem reasons `hosted_paused`, `hosted_suspended`):
    /// a definite refusal with nothing queued, though it comes as a 503.
    case hostedPaused
    /// As `hostedPaused` for what is refused; the account is suspended, not lapsed, so it says so.
    case hostedSuspended
    /// The request itself was malformed (bad job ID, payload not a JSON object).
    case invalid
}

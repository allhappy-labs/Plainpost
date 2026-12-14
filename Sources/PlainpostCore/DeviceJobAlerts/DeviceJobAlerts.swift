import Foundation
import PlainpostProtocolTypes

/// What this device's Send Later and follow-up jobs (a Direct account's, on the Mac: CR-12) mean for its alerts, read
/// from the core's jobs. The core runs and decides them; this only says which alerts should exist, so
/// `DeviceJobAlertPresenter` squares the system's with it. No state of its own.
public struct DeviceJobAlerts: Equatable, Sendable {
    /// A follow-up still waiting for its time, with Alert Me on: its alert is pending for that time.
    public struct FollowUp: Equatable, Sendable {
        public let jobID: String
        public let accountID: AccountID
        /// The sent draft's ID: the sent message is `<draftID@plainpost.local>`, which a tap opens.
        public let draftID: DraftID
        public let dueAt: Date
        public let recipients: [String]
        public let subject: String

        public init(jobID: String, accountID: AccountID, draftID: DraftID, dueAt: Date, recipients: [String], subject: String) {
            self.jobID = jobID
            self.accountID = accountID
            self.draftID = draftID
            self.dueAt = dueAt
            self.recipients = recipients
            self.subject = subject
        }
    }

    /// A Send Later this device didn't send because it was off a day past its time (`missed`): the draft is kept.
    public struct MissedSend: Equatable, Sendable {
        public let jobID: String
        public let accountID: AccountID
        /// The kept draft, which a tap opens.
        public let draftID: DraftID
        public let dueAt: Date
        /// When the core gave up on it: alerts go once, for misses after the last ones alerted.
        public let finishedAt: Date
        public let subject: String

        public init(jobID: String, accountID: AccountID, draftID: DraftID, dueAt: Date, finishedAt: Date, subject: String) {
            self.jobID = jobID
            self.accountID = accountID
            self.draftID = draftID
            self.dueAt = dueAt
            self.finishedAt = finishedAt
            self.subject = subject
        }
    }

    public let followUps: [FollowUp]
    public let missedSends: [MissedSend]

    public init(followUps: [FollowUp], missedSends: [MissedSend]) {
        self.followUps = followUps
        self.missedSends = missedSends
    }

    public static let none = DeviceJobAlerts(followUps: [], missedSends: [])

    /// The job states a read for `init(jobs:subject:)` needs: live follow-ups and failed sends.
    public static let jobStates: [CoreAPIV1.CoreJobState] = [.scheduled, .running, .failed]

    /// The alerts the core's jobs call for: each live `directFollowUp` with Alert Me on, and each `directSendLater`
    /// that failed `missed`. `subject` names a kept draft (a Send Later's job holds only its ID).
    public init(jobs: [CoreAPIV1.CoreJob], subject: (DraftID) -> String?) {
        var followUps: [FollowUp] = []
        var missed: [MissedSend] = []
        for job in jobs {
            switch job.jobKind {
            case .directFollowUp:
                // A parked one (due, #96) already alerted at its time: it waits in Follow-ups, with no alert pending.
                guard job.state == .scheduled || job.state == .running, let payload = job.followUp, payload.alerts,
                      payload.due != true else { continue }
                followUps.append(FollowUp(
                    jobID: job.jobID, accountID: AccountID(job.accountID), draftID: DraftID(payload.draftID),
                    dueAt: Date(timeIntervalSince1970: job.dueAt),
                    recipients: payload.to ?? [], subject: payload.subject ?? subject(DraftID(payload.draftID)) ?? ""))
            case .directSendLater:
                guard job.state == .failed, job.failure == .missed, let finishedAt = job.finishedAt,
                      let draftID = job.undoSend.map({ DraftID($0.draftID) }) else { continue }
                missed.append(MissedSend(
                    jobID: job.jobID, accountID: AccountID(job.accountID), draftID: draftID,
                    dueAt: Date(timeIntervalSince1970: job.dueAt), finishedAt: Date(timeIntervalSince1970: finishedAt),
                    subject: subject(draftID) ?? ""))
            default:
                continue
            }
        }
        self.init(followUps: followUps, missedSends: missed)
    }
}

import PlainpostCore
import SwiftUI

/// Where an agent's send request stands, as both apps show it.
public enum ApprovalRequestState: Equatable, Sendable {
    /// Waiting for a decision.
    case awaitingReview
    /// Waiting for a decision that needs Touch ID or the device password.
    case needsAuthentication
    /// Approved and on its way.
    case sending
    case sent
    /// The send was interrupted where it can't tell whether the message left.
    case possiblySent
    case failed
    /// Declined by the user.
    case declined
    case cancelled
    /// Waited past its expiry without a decision.
    case expired

    init(status: String, requiresAuthentication: Bool, expiresAt: Date?, now: Date) {
        switch SendRequestStatus(rawValue: status.lowercased()) {
        case .pending?:
            if let expiresAt, expiresAt <= now {
                self = .expired
            } else {
                self = requiresAuthentication ? .needsAuthentication : .awaitingReview
            }
        case .approved?, .sending?: self = .sending
        case .sent?: self = .sent
        case .deliveryUncertain?: self = .possiblySent
        case .failed?: self = .failed
        case .denied?: self = .declined
        case .cancelled?: self = .cancelled
        case .expired?: self = .expired
        case nil: self = .failed
        }
    }

    public var awaitsReview: Bool { self == .awaitingReview || self == .needsAuthentication }

    /// Needs the user's attention after the fact: a failed or possibly-sent send.
    var needsAttention: Bool { self == .failed || self == .possiblySent }

    /// The short status a row and the review's pill show.
    var title: String {
        switch self {
        case .awaitingReview: "Waiting for review"
        case .needsAuthentication: "Needs authentication"
        case .sending: "Sending"
        case .sent: "Sent"
        case .possiblySent: "May have been sent"
        case .failed: "Failed"
        case .declined: "Declined"
        case .cancelled: "Cancelled"
        case .expired: "Expired"
        }
    }

    var systemImage: String {
        switch self {
        case .awaitingReview: "clock"
        case .needsAuthentication: "lock.shield"
        case .sending: "paperplane"
        case .sent: "checkmark.circle.fill"
        case .possiblySent: "questionmark.circle.fill"
        case .failed: "exclamationmark.circle.fill"
        case .declined: "xmark.circle"
        case .cancelled: "minus.circle"
        case .expired: "hourglass"
        }
    }

    var tint: Color {
        switch self {
        case .awaitingReview, .sending: PlainpostTokens.Palette.accent
        case .needsAuthentication, .possiblySent: .orange
        case .sent: .green
        case .failed: .red
        case .declined, .cancelled, .expired: .secondary
        }
    }

    /// One sentence under the review when there is nothing left to decide.
    var closedDetail: String? {
        switch self {
        case .awaitingReview, .needsAuthentication: nil
        case .sending: "Approved. The message is being sent."
        case .sent: "Approved and sent."
        case .possiblySent: ApprovalsCopy.possiblySentMessage
        case .failed: "Approved, but the send failed. The message wasn't sent."
        case .declined: "You declined this request. It wasn't sent."
        case .cancelled: "The agent withdrew this request."
        case .expired: ApprovalsCopy.expiredMessage
        }
    }
}

/// How an approval request's status and fields read. A possibly-sent request has its own
/// wording: it must not look like a failure to retry.
enum ApprovalStatusPresentation {
    static let deliveryUncertain = SendRequestStatus.deliveryUncertain.rawValue

    static func title(for status: String) -> String {
        ApprovalRequestState(status: status, requiresAuthentication: false, expiresAt: nil, now: Date()).title
    }

    static func subject(_ subject: String) -> String {
        let trimmed = subject.trimmingCharacters(in: .whitespacesAndNewlines)
        return trimmed.isEmpty ? "(No subject)" : trimmed
    }

    /// A risk flag as a person reads it: `external_recipient` → "External recipient".
    static func riskTitle(_ flag: String) -> String {
        switch RiskFlag(rawValue: flag) {
        case .externalRecipient?: return "External recipient"
        case .newRecipient?: return "New recipient"
        case .manyRecipients?: return "Many recipients"
        case .attachmentPresent?: return "Has attachments"
        case .emptySubject?: return "No subject"
        case .suspiciousLink?: return "Contains links"
        case .replyToMismatch?: return "Reply-To differs"
        case .aiGeneratedBody?: return "Written by AI"
        case .bccPresent?: return "Has Bcc"
        case .agentRequestedSend?: return "Requested by an agent"
        case .draftChangedAfterRequest?: return "Changed after request"
        case nil:
            let spaced = flag.replacingOccurrences(of: "_", with: " ")
            return spaced.prefix(1).uppercased() + spaced.dropFirst()
        }
    }

    /// The flags worth a reader's attention, readable. Every request here comes from an agent,
    /// and attachments have their own list, so those two flags say nothing new.
    static func riskTitles(_ flags: [String]) -> [String] {
        let implied = [RiskFlag.attachmentPresent.rawValue, RiskFlag.agentRequestedSend.rawValue]
        return flags.filter { !implied.contains($0) }.map(riskTitle)
    }

    /// "5 min ago", "Yesterday": when the agent asked, as a row's date.
    static func requestedText(_ date: Date?, now: Date = Date()) -> String {
        guard let date else { return "" }
        let formatter = RelativeDateTimeFormatter()
        formatter.unitsStyle = .short
        if now.timeIntervalSince(date) < 60 { return "Just now" }
        return formatter.localizedString(for: date, relativeTo: now)
    }

    /// "Expires in 3 hr" while waiting for review.
    static func expiryText(_ date: Date?, now: Date = Date()) -> String? {
        guard let date, date > now else { return nil }
        let formatter = RelativeDateTimeFormatter()
        formatter.unitsStyle = .short
        return "Expires \(formatter.localizedString(for: date, relativeTo: now))"
    }
}

/// Agent Approvals' words and symbol, the same on both apps: the drawer row, the command, the
/// screen's title, its empty states and its refresh failure.
enum ApprovalsCopy {
    static let title = "Agent Approvals"
    static let systemImage = "checkmark.seal"
    static let emptyTitle = "No Requests"
    static let emptyMessage = "When an agent asks to send an email, it waits here until you send or decline it."
    static func emptyTitle(for filter: ApprovalQueueFilter) -> String {
        switch filter {
        case .pending: "Nothing to Review"
        case .failed: "No Failed Sends"
        default: emptyTitle
        }
    }
    static func emptyMessage(for filter: ApprovalQueueFilter) -> String {
        switch filter {
        case .failed: "Approved requests that couldn't be sent show here."
        default: emptyMessage
        }
    }
    /// Never "try again": asking to send it again would be refused.
    static let possiblySentMessage = "This message may have been sent. Check Sent before sending it again."
    static let expiredMessage = "This request expired. Ask the agent to send it again."
    static let selectTitle = "No Request Selected"
    static let selectMessage = "Choose a request to review what the agent wants to send."
    static let refreshFailureImage = "exclamationmark.triangle"
    static let refreshFailureIdentifier = "approvals.refresh-failure"
}

/// A pending request past its expiry is never sent, whatever the screen showed when Send was
/// pressed.
enum ApprovalExpiry {
    static func requireUnexpired(_ request: SendRequest, now: Date = Date()) throws {
        if request.status == .pending, let expiresAt = request.expiresAt, expiresAt <= now {
            throw PlainpostError.validationFailed("This request expired.")
        }
    }
}

/// One safety check on a request, as the review's tags show it: written by AI is worth knowing
/// but no warning; the rest are.
struct ApprovalCheck: Equatable {
    let title: String
    let isWarning: Bool

    static func checks(_ flags: [String]) -> [ApprovalCheck] {
        let implied = [RiskFlag.attachmentPresent.rawValue, RiskFlag.agentRequestedSend.rawValue]
        return flags.filter { !implied.contains($0) }.map {
            ApprovalCheck(title: ApprovalStatusPresentation.riskTitle($0), isWarning: $0 != RiskFlag.aiGeneratedBody.rawValue)
        }
    }
}

extension MailListHeaderModel {
    /// Agent Approvals' filters as list header tabs: Pending and Failed with their counts. Pending counts the held
    /// changes waiting too (`heldPending`), which it lists above the send requests.
    static func approvalTabs(items: [ApprovalQueueItemModel], heldPending: Int = 0) -> [MailListHeaderTab] {
        ApprovalQueueFilter.defaultFilters.map { filter in
            let count = filter == .all ? 0 : items.filter { filter.matches($0) }.count + (filter == .pending ? heldPending : 0)
            return MailListHeaderTab(id: filter.rawValue, title: filter.title, count: count > 0 ? count : nil)
        }
    }
}

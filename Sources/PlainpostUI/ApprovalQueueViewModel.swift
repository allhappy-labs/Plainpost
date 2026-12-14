import Foundation
import PlainpostAccountRuntime
import PlainpostCore
#if os(macOS)
import AppKit
#elseif canImport(UIKit)
import UIKit
#endif
import PlainpostDB
import Combine

public struct ApprovalQueueAttachmentModel: Equatable, Sendable, Identifiable {
    public let id: String
    public let filename: String
    public let mimeType: String
    public let byteCount: Int

    public init(id: String, filename: String, mimeType: String, byteCount: Int) {
        self.id = id
        self.filename = filename
        self.mimeType = mimeType
        self.byteCount = byteCount
    }
}

public struct ApprovalQueueReviewDetails: Equatable, Sendable {
    public let from: String
    public let to: [String]
    public let cc: [String]
    public let bcc: [String]
    public let bodyPlain: String
    public let attachments: [ApprovalQueueAttachmentModel]
    public let requestReason: String?
    public let riskScore: Int

    public init(
        from: String,
        to: [String],
        cc: [String],
        bcc: [String],
        bodyPlain: String,
        attachments: [ApprovalQueueAttachmentModel],
        requestReason: String?,
        riskScore: Int
    ) {
        self.from = from
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.bodyPlain = bodyPlain
        self.attachments = attachments
        self.requestReason = requestReason
        self.riskScore = riskScore
    }
}

public struct ApprovalQueueItemModel: Equatable, Sendable, Identifiable {
    public let id: String
    public let agentName: String
    public let subject: String
    public let recipientSummary: String
    public let riskFlags: [String]
    public let hasAttachments: Bool
    public let requiresAuthentication: Bool
    public let status: String
    public let reviewDetails: ApprovalQueueReviewDetails?
    /// When the request stops waiting for review; nil for requests made before expiry existed.
    public let expiresAt: Date?

    public init(
        id: String,
        agentName: String,
        subject: String,
        recipientSummary: String,
        riskFlags: [String],
        hasAttachments: Bool,
        requiresAuthentication: Bool = false,
        status: String,
        reviewDetails: ApprovalQueueReviewDetails? = nil,
        expiresAt: Date? = nil
    ) {
        self.id = id
        self.agentName = agentName
        self.subject = subject
        self.recipientSummary = recipientSummary
        self.riskFlags = riskFlags
        self.hasAttachments = hasAttachments
        self.requiresAuthentication = requiresAuthentication
        self.status = status
        self.reviewDetails = reviewDetails
        self.expiresAt = expiresAt
    }

    /// When the agent asked: a request expires a fixed time after it is made.
    public var requestedAt: Date? {
        expiresAt.map { $0.addingTimeInterval(-SendRequestPolicy.approvalLifetime) }
    }

    /// Where the request stands at `now`: a pending request past its expiry can no longer be sent.
    public func state(now: Date = Date()) -> ApprovalRequestState {
        ApprovalRequestState(status: status, requiresAuthentication: requiresAuthentication, expiresAt: expiresAt, now: now)
    }

    /// Waiting for a decision: pending and not expired.
    public func awaitsReview(now: Date = Date()) -> Bool { state(now: now).awaitsReview }

    func with(status: String) -> ApprovalQueueItemModel {
        ApprovalQueueItemModel(
            id: id, agentName: agentName, subject: subject, recipientSummary: recipientSummary, riskFlags: riskFlags,
            hasAttachments: hasAttachments, requiresAuthentication: requiresAuthentication, status: status,
            reviewDetails: reviewDetails, expiresAt: expiresAt
        )
    }

    /// Newest request first; requests without a time (made before expiry existed) last.
    static func newestFirst(_ items: [ApprovalQueueItemModel]) -> [ApprovalQueueItemModel] {
        items.enumerated().sorted { lhs, rhs in
            switch (lhs.element.expiresAt, rhs.element.expiresAt) {
            case let (l?, r?) where l != r: l > r
            case (.some, nil): true
            case (nil, .some): false
            default: lhs.offset > rhs.offset
            }
        }.map(\.element)
    }
}

extension ApprovalQueueItemModel {
    /// A stored request and its draft as both apps list them: recipients with the names the
    /// draft has for them ("Priya Shah <priya@…>"), the request's expiry for its time.
    static func make(request: SendRequest, draft: Draft, requiresAuthentication: Bool) -> ApprovalQueueItemModel {
        ApprovalQueueItemModel(
            id: request.id.rawValue,
            agentName: request.requestedBy,
            subject: draft.subject,
            recipientSummary: draft.displayRecipients(draft.to + draft.cc + draft.bcc).joined(separator: ", "),
            riskFlags: request.riskFlags.map(\.rawValue),
            hasAttachments: !draft.attachments.isEmpty,
            requiresAuthentication: requiresAuthentication,
            status: request.status.rawValue,
            reviewDetails: ApprovalQueueReviewDetails(
                from: draft.from.rawValue,
                to: draft.displayRecipients(draft.to),
                cc: draft.displayRecipients(draft.cc),
                bcc: draft.displayRecipients(draft.bcc),
                bodyPlain: draft.bodyPlain,
                attachments: draft.attachments.map {
                    ApprovalQueueAttachmentModel(id: $0.id, filename: $0.filename, mimeType: $0.mimeType, byteCount: $0.data.count)
                },
                requestReason: request.reason,
                riskScore: request.riskScore
            ),
            expiresAt: request.expiresAt
        )
    }
}

public protocol ApprovalQueueHandling: Sendable {
    func items() throws -> [ApprovalQueueItemModel]
    func approve(requestID: String, username: String, password: String) async throws
    func deny(requestID: String, reason: String?) async throws
}

/// When a send request asks the user to authenticate before it is approved.
public enum ApprovalQueueAuthentication {
    public static var riskScoreThreshold: Int { 45 }

    /// Whether approving `request` asks the user to authenticate first (Touch ID / passcode).
    public static func requiresAuthentication(_ request: SendRequest) -> Bool {
        request.riskScore >= riskScoreThreshold
    }

    /// The gate every approval passes before anything is sent, on both apps: a high-risk request
    /// is approved only once `authenticator` succeeds; its refusal throws and nothing is sent.
    public static func authorizeApproval(
        of request: SendRequest, draftSubject: String, authenticator: any LocalApprovalAuthenticating
    ) async throws {
        guard requiresAuthentication(request) else { return }
        try await authenticator.authenticate(reason: "Authenticate to approve high-risk send \"\(draftSubject)\".")
    }
}

public protocol ApprovalQueueReadableStore: ApprovalSendStore, DraftRepository {
    var approvalQueueRequests: [SendRequest] { get }
}

#if DEBUG
extension InMemoryMailStore: ApprovalQueueReadableStore {}
#endif
extension SQLiteMailStore: ApprovalQueueReadableStore {}

/// Agent Approvals' outcome lines, announced to VoiceOver on both apps (the send queue's and the held changes').
@MainActor
enum ApprovalAnnouncement {
    static func post(_ message: String?) {
        guard let message, !message.isEmpty else { return }
#if os(macOS)
        NSAccessibility.post(
            element: NSApplication.shared,
            notification: .announcementRequested,
            userInfo: [
                .announcement: message,
                .priority: NSAccessibilityPriorityLevel.medium.rawValue
            ]
        )
#elseif canImport(UIKit)
        UIAccessibility.post(notification: .announcement, argument: message)
#endif
    }
}

/// What happened when a request was last acted on, shown on that request's review only.
public struct ApprovalOutcome: Equatable, Sendable {
    public let message: String
    public let isFailure: Bool
}

@MainActor
public final class ApprovalQueueViewModel: ObservableObject {
    /// Newest first.
    @Published public private(set) var items: [ApprovalQueueItemModel]
    /// The request being approved or denied. A background refresh never sets it, so it never
    /// blocks Send or spins a review's progress.
    @Published public private(set) var actingRequestID: String?
    @Published public private(set) var isRefreshing = false
    /// Why the last refresh failed, until one succeeds. Unlike `statusMessage`, an approval's
    /// outcome never replaces it, so a list can keep showing that it's stale.
    @Published public private(set) var refreshFailure: String?
    /// The last action's or refresh's message, announced to VoiceOver.
    @Published public private(set) var statusMessage: String? {
        didSet {
            announceStatusMessage()
        }
    }
    /// The progress or outcome of each request acted on, by request id.
    @Published public private(set) var outcomes: [String: ApprovalOutcome] = [:]
    /// Requests sent or declined from this list: they stay listed, with how they ended, until
    /// the filter changes or the list is left, so a Send doesn't make its review vanish.
    @Published public private(set) var recentlyActedIDs: Set<String> = []

    private let queue: ApprovalQueueHandling

    public init(queue: ApprovalQueueHandling, items: [ApprovalQueueItemModel] = []) {
        self.queue = queue
        self.items = ApprovalQueueItemModel.newestFirst(items)
    }

    /// An approval or denial is running.
    public var isWorking: Bool { actingRequestID != nil }

    private func announceStatusMessage() {
        ApprovalAnnouncement.post(statusMessage)
    }

    /// Requests waiting for a decision (pending and not expired): the drawer's count.
    public var pendingItemCount: Int {
        let now = Date()
        return items.filter { $0.awaitsReview(now: now) }.count
    }

    public func outcome(for requestID: String) -> ApprovalOutcome? { outcomes[requestID] }

    /// The list moved on (another filter, or left): acted requests list by their state again.
    public func forgetRecentActions() {
        if !recentlyActedIDs.isEmpty { recentlyActedIDs = [] }
    }

    /// `filter`'s requests, plus the ones acted on here since the list was opened.
    public func items(matching filter: ApprovalQueueFilter) -> [ApprovalQueueItemModel] {
        items.filter { filter.matches($0) || recentlyActedIDs.contains($0.id) }
    }

    public func refresh() async throws {
        try Task.checkCancellation()
        isRefreshing = true
        defer { isRefreshing = false }
        do {
            let refreshed = try queue.items()
            // A synchronous store read may finish after its caller was cancelled.
            try Task.checkCancellation()
            items = ApprovalQueueItemModel.newestFirst(refreshed)
            refreshFailure = nil
        } catch {
            if !Task.isCancelled {
                statusMessage = Self.refreshFailureMessage
                refreshFailure = Self.refreshFailureMessage
            }
            throw error
        }
    }

    static let refreshFailureMessage = "Couldn't refresh requests. The list may be out of date."

    public func approve(requestID: String, username: String, password: String) async throws {
        guard actingRequestID == nil else {
            statusMessage = "Another request is being handled."
            throw PlainpostError.validationFailed("Another request is being handled.")
        }
        if let item = items.first(where: { $0.id == requestID }), item.state() == .expired {
            setOutcome(requestID, Self.expiredMessage, failure: true)
            throw PlainpostError.validationFailed(Self.expiredMessage)
        }
        actingRequestID = requestID
        recentlyActedIDs.insert(requestID)
        defer { actingRequestID = nil }
        setOutcome(requestID, requiresAuthentication(requestID: requestID) ? "Waiting for authentication…" : "Sending…", failure: false)
        do {
            let subject = try subject(for: requestID)
            try await queue.approve(requestID: requestID, username: username, password: password)
            recordCompletedAction(requestID: requestID, status: SendRequestStatus.sent.rawValue)
            refreshAfterCompletedAction()
            setOutcome(requestID, "Sent “\(subject)”", failure: false)
        } catch {
            refreshAfterCompletedAction()
            let possiblySent = items.first(where: { $0.id == requestID })?.status == ApprovalStatusPresentation.deliveryUncertain
            setOutcome(
                requestID,
                possiblySent || SMTPDeliveryAmbiguity.isAmbiguous(error) ? Self.possiblySentMessage : Self.failureMessage(for: .approve, error: error),
                failure: true
            )
            throw error
        }
    }

    static var possiblySentMessage: String { ApprovalsCopy.possiblySentMessage }
    static var expiredMessage: String { ApprovalsCopy.expiredMessage }

    func approveUsingConfiguredCredentials(requestID: String) async throws {
        try await approve(requestID: requestID, username: "", password: "")
    }

    public func deny(requestID: String, reason: String? = nil) async throws {
        guard actingRequestID == nil else {
            statusMessage = "Another request is being handled."
            throw PlainpostError.validationFailed("Another request is being handled.")
        }
        actingRequestID = requestID
        recentlyActedIDs.insert(requestID)
        defer { actingRequestID = nil }
        setOutcome(requestID, "Declining…", failure: false)
        do {
            let subject = try subject(for: requestID)
            try await queue.deny(requestID: requestID, reason: reason)
            recordCompletedAction(requestID: requestID, status: SendRequestStatus.denied.rawValue)
            refreshAfterCompletedAction()
            setOutcome(requestID, "Declined “\(subject)”. It won't be sent.", failure: false)
        } catch {
            setOutcome(requestID, Self.failureMessage(for: .deny, error: error), failure: true)
            throw error
        }
    }

    private func setOutcome(_ requestID: String, _ message: String, failure: Bool) {
        outcomes[requestID] = ApprovalOutcome(message: message, isFailure: failure)
        statusMessage = message
    }

    private func subject(for requestID: String) throws -> String {
        if let item = items.first(where: { $0.id == requestID }) {
            return ApprovalStatusPresentation.subject(item.subject)
        }
        let loadedItems = try queue.items()
        items = ApprovalQueueItemModel.newestFirst(loadedItems)
        return loadedItems.first(where: { $0.id == requestID }).map { ApprovalStatusPresentation.subject($0.subject) } ?? requestID
    }

    private func requiresAuthentication(requestID: String) -> Bool {
        items.first(where: { $0.id == requestID })?.requiresAuthentication ?? false
    }

    private func recordCompletedAction(requestID: String, status: String) {
        items = items.map { $0.id == requestID ? $0.with(status: status) : $0 }
    }

    private func refreshAfterCompletedAction() {
        // The action has already committed in the operation worker. A transient
        // projection read must not turn that success into a false failure or
        // leave the completed request visible in the Pending filter.
        if let refreshedItems = try? queue.items() {
            items = ApprovalQueueItemModel.newestFirst(refreshedItems)
        }
    }

    private enum ApprovalAction {
        case approve
        case deny
    }

    private static func failureMessage(for action: ApprovalAction, error: Error) -> String {
        let verb = action == .approve ? "Couldn't send" : "Couldn't decline"
        if let authenticationError = error as? LocalApprovalAuthenticationError {
            switch authenticationError {
            case .denied:
                return "Not sent. Authentication was cancelled."
            case .unavailable:
                return "\(verb). Authentication isn't available on this device."
            }
        }
        if let mailError = error as? PlainpostError {
            let detail: String
            switch mailError {
            case .permissionDenied(let message), .validationFailed(let message), .notFound(let message):
                detail = message
            }
            return "\(verb). \(detail)"
        }
        return "\(verb). Try again."
    }

    public static func preview() -> ApprovalQueueViewModel {
        ApprovalQueueViewModel(
            queue: PreviewApprovalQueue(),
            items: PreviewApprovalQueue.previewItems
        )
    }
}

private struct PreviewApprovalQueue: ApprovalQueueHandling {
    static let previewItems = [
        ApprovalQueueItemModel(
            id: "APR-2025-0514-1024",
            agentName: "Jessica Sun",
            subject: "Intro to Strategic Finance partnership",
            recipientSummary: "Emily Jones, Max Harper +2",
            riskFlags: ["External recipients", "Contains financial terms", "Introduces new partnership"],
            hasAttachments: true,
            requiresAuthentication: true,
            status: "pending",
            reviewDetails: ApprovalQueueReviewDetails(
                from: "jessica@bbb.vc",
                to: ["emily@aaa.capital", "max@bb8.finance"],
                cc: [],
                bcc: [],
                bodyPlain: """
                Hi Emily,

                I'd like to introduce you to Max Harper. Max is the founder and CEO of BB8, an AI-native financial planning platform for founders and finance teams.

                Max, Emily leads Strategic Finance at AAA Capital. I would love to see if there is a fit for a short introduction this week.

                Best,
                Jessica
                """,
                attachments: [
                    ApprovalQueueAttachmentModel(id: "att-overview", filename: "Strategic Finance Overview.pdf", mimeType: "application/pdf", byteCount: 1_258_291),
                    ApprovalQueueAttachmentModel(id: "att-terms", filename: "Term Sheet (draft).xlsx", mimeType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", byteCount: 319_488)
                ],
                requestReason: "Intro email and context for a potential strategic finance partnership.",
                riskScore: 78
            )
        ),
        ApprovalQueueItemModel(
            id: "APR-2025-0514-0958",
            agentName: "John Smith",
            subject: "Q2 Board Update",
            recipientSummary: "board@aaa.capital",
            riskFlags: ["External recipients"],
            hasAttachments: true,
            status: "pending"
        ),
        ApprovalQueueItemModel(
            id: "APR-2025-0514-0941",
            agentName: "Diana Jones",
            subject: "Re: Vendor contract review",
            recipientSummary: "legal@acmelegal.com",
            riskFlags: ["External recipients"],
            hasAttachments: false,
            status: "pending"
        ),
        ApprovalQueueItemModel(
            id: "APR-2025-0513-1700",
            agentName: "Linear",
            subject: "Customer data export",
            recipientSummary: "exports@datahub.io",
            riskFlags: ["High risk data export", "External recipients"],
            hasAttachments: false,
            requiresAuthentication: true,
            status: "failed"
        ),
        ApprovalQueueItemModel(
            id: "APR-2025-0513-1540",
            agentName: "Jessica Sun",
            subject: "Marketing plan alignment",
            recipientSummary: "team@bbbventures.com",
            riskFlags: [],
            hasAttachments: true,
            status: "sent"
        ),
        ApprovalQueueItemModel(
            id: "APR-2025-0513-1204",
            agentName: "Lenny's Newsletter",
            subject: "Investment memo - April",
            recipientSummary: "investors@acmefund.com",
            riskFlags: ["External recipients", "Financial terms"],
            hasAttachments: true,
            requiresAuthentication: true,
            status: "pending"
        )
    ]

    func items() throws -> [ApprovalQueueItemModel] {
        Self.previewItems
    }

    func approve(requestID: String, username: String, password: String) async throws {}

    func deny(requestID: String, reason: String?) async throws {}
}

import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

/// Agent Approvals' shared model and copy: one set of tests for the Mac and the iPhone.
@MainActor
final class ApprovalPresentationTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    private func item(_ id: String, status: String = "pending", expiresIn: TimeInterval? = 3_600,
                      flags: [String] = [], auth: Bool = false) -> ApprovalQueueItemModel {
        ApprovalQueueItemModel(id: id, agentName: "Helper", subject: "Quote", recipientSummary: "Priya Shah <priya@example.com>",
                               riskFlags: flags, hasAttachments: false, requiresAuthentication: auth, status: status,
                               expiresAt: expiresIn.map { now.addingTimeInterval($0) })
    }

    func testAPendingRequestPastItsExpiryIsExpiredAndNoLongerPending() {
        XCTAssertEqual(item("a").state(now: now), .awaitingReview)
        XCTAssertEqual(item("a", auth: true).state(now: now), .needsAuthentication)
        let expired = item("a", expiresIn: -1)
        XCTAssertEqual(expired.state(now: now), .expired)
        XCTAssertFalse(expired.awaitsReview(now: now))
        XCTAssertEqual(item("a", expiresIn: nil).state(now: now), .awaitingReview, "requests made before expiry existed stay reviewable")
    }

    func testEveryStoredStatusHasItsOwnState() {
        let expected: [String: ApprovalRequestState] = [
            "approved": .sending, "sending": .sending, "sent": .sent, "delivery_uncertain": .possiblySent,
            "failed": .failed, "denied": .declined, "cancelled": .cancelled, "expired": .expired,
        ]
        for (status, state) in expected {
            XCTAssertEqual(item("a", status: status).state(now: now), state, status)
            XCTAssertNotNil(state.closedDetail, status)
        }
    }

    func testFiltersFollowTheState() {
        XCTAssertTrue(ApprovalQueueFilter.pending.matches(item("a")))
        let expired = ApprovalQueueItemModel(id: "e", agentName: "Helper", subject: "Old", recipientSummary: "", riskFlags: [],
                                             hasAttachments: false, status: "pending", expiresAt: Date().addingTimeInterval(-60))
        XCTAssertFalse(ApprovalQueueFilter.pending.matches(expired), "filters read the clock")
        XCTAssertTrue(ApprovalQueueFilter.failed.matches(item("a", status: "failed")))
        XCTAssertTrue(ApprovalQueueFilter.failed.matches(item("a", status: "delivery_uncertain")), "may have been sent needs a look too")
        XCTAssertFalse(ApprovalQueueFilter.failed.matches(item("a", status: "denied")))
    }

    func testRequestsListNewestFirst() {
        let items = [item("old", expiresIn: 100), item("legacy", expiresIn: nil), item("new", expiresIn: 900)]
        XCTAssertEqual(ApprovalQueueItemModel.newestFirst(items).map(\.id), ["new", "old", "legacy"])
        let model = ApprovalQueueViewModel(queue: StaticApprovalQueue(items: []), items: items)
        XCTAssertEqual(model.items.map(\.id), ["new", "old", "legacy"])
    }

    func testRiskFlagsReadAsWordsAndSkipWhatEveryRequestHas() {
        XCTAssertEqual(ApprovalStatusPresentation.riskTitles(["agent_requested_send", "attachment_present", "bcc_present", "suspicious_link"]),
                       ["Has Bcc", "Contains links"])
        XCTAssertEqual(ApprovalStatusPresentation.riskTitle("something_new"), "Something new")
        XCTAssertEqual(ApprovalCheck.checks(["ai_generated_body", "bcc_present"]),
                       [ApprovalCheck(title: "Written by AI", isWarning: false), ApprovalCheck(title: "Has Bcc", isWarning: true)])
    }

    func testRowShowsWhenAskedAndHowARequestEnded() {
        let waiting = MailRowContent.approval(item("a", expiresIn: SendRequestPolicy.approvalLifetime - 600,
                                                    flags: ["agent_requested_send", "ai_generated_body"]), now: now)
        XCTAssertEqual(waiting.title, "Priya Shah")
        XCTAssertFalse(waiting.date.isEmpty, "the time the agent asked")
        XCTAssertNil(waiting.note, "nothing beyond what every agent draft has")
        XCTAssertEqual(waiting.preview, "Requested by Helper")

        let risky = MailRowContent.approval(item("a", flags: ["bcc_present"], auth: true), now: now)
        XCTAssertEqual(risky.note?.text, "Has Bcc")
        XCTAssertEqual(risky.icons.map(\.systemImage), ["lock.shield"])

        let declined = MailRowContent.approval(item("a", status: "denied"), now: now)
        XCTAssertEqual(declined.note?.text, "Declined")
        let expired = MailRowContent.approval(item("a", expiresIn: -5, auth: true), now: now)
        XCTAssertEqual(expired.note?.text, "Expired")
        XCTAssertTrue(expired.icons.isEmpty, "no lock on a request that can't be sent")
    }

    func testApprovalTabsCountPendingAndFailed() {
        let tabs = MailListHeaderModel.approvalTabs(items: [item("a"), item("b"), item("c", status: "failed"), item("d", status: "sent")])
        XCTAssertEqual(tabs.map(\.title), ["Pending", "Failed", "All activity"])
        XCTAssertEqual(tabs.map(\.count), [2, 1, nil])
    }

    func testExpiredRequestsAreRefusedBeforeAnythingIsSent() async {
        let queue = StaticApprovalQueue(items: [])
        let model = ApprovalQueueViewModel(queue: queue, items: [
            ApprovalQueueItemModel(id: "x", agentName: "Helper", subject: "Old", recipientSummary: "a@example.com",
                                   riskFlags: [], hasAttachments: false, status: "pending", expiresAt: Date().addingTimeInterval(-60)),
        ])
        do {
            try await model.approve(requestID: "x", username: "", password: "")
            XCTFail("expired requests are not sent")
        } catch {}
        XCTAssertEqual(queue.approvals.value, 0)
        XCTAssertEqual(model.outcome(for: "x"), ApprovalOutcome(message: ApprovalsCopy.expiredMessage, isFailure: true))

        let request = SendRequest(id: SendRequestID("srq"), draftID: DraftID("d"), requestedBy: "a", status: .pending,
                                  requestedDraftHash: "", riskScore: 0, riskFlags: [], reason: nil, approvedBy: nil,
                                  approvedDraftHash: nil, expiresAt: now)
        XCTAssertThrowsError(try ApprovalExpiry.requireUnexpired(request, now: now))
        XCTAssertNoThrow(try ApprovalExpiry.requireUnexpired(request, now: now.addingTimeInterval(-1)))
    }

    /// A background refresh used to share the working flag: Send pressed during one failed
    /// with "Approval already in progress", and every refresh spun the review's progress.
    func testARefreshInFlightNeverBlocksSendOrShowsProgress() async throws {
        let queue = StaticApprovalQueue(items: [item("a", expiresIn: nil)])
        let model = ApprovalQueueViewModel(queue: queue, items: [item("a", expiresIn: nil)])
        var seenDuringRead: (refreshing: Bool, working: Bool)?
        queue.onRead = { MainActor.assumeIsolated { seenDuringRead = (model.isRefreshing, model.isWorking) } }
        try await model.refresh()
        XCTAssertEqual(seenDuringRead?.refreshing, true)
        XCTAssertEqual(seenDuringRead?.working, false, "a refresh is not an action")
        queue.onRead = nil
        try await model.approve(requestID: "a", username: "", password: "")
        XCTAssertEqual(queue.approvals.value, 1)
        XCTAssertEqual(model.outcome(for: "a")?.message, "Sent “Quote”")
        XCTAssertNil(model.outcome(for: "other"), "an outcome belongs to its own request")
        XCTAssertNil(model.actingRequestID)
    }

    /// Sent from Pending, a request stays listed (reading Sent) until the filter changes, so
    /// its review doesn't vanish under the pointer.
    func testAnActedRequestStaysListedUntilTheListMovesOn() async throws {
        let queue = StaticApprovalQueue(items: [item("a", status: "sent", expiresIn: nil), item("b", expiresIn: nil)])
        let model = ApprovalQueueViewModel(queue: queue, items: [item("a", expiresIn: nil), item("b", expiresIn: nil)])
        try await model.approve(requestID: "a", username: "", password: "")
        XCTAssertEqual(model.items(matching: .pending).map(\.id).sorted(), ["a", "b"])
        XCTAssertEqual(model.items.first { $0.id == "a" }?.state(), .sent)
        model.forgetRecentActions()
        XCTAssertEqual(model.items(matching: .pending).map(\.id), ["b"])
    }
}

private final class Counter: @unchecked Sendable {
    private let lock = NSLock()
    private var count = 0
    var value: Int { lock.withLock { count } }
    func increment() { lock.withLock { count += 1 } }
}

private final class StaticApprovalQueue: ApprovalQueueHandling, @unchecked Sendable {
    let stored: [ApprovalQueueItemModel]
    let approvals = Counter()
    var onRead: (() -> Void)?

    init(items: [ApprovalQueueItemModel]) { stored = items }

    func items() throws -> [ApprovalQueueItemModel] {
        onRead?()
        return stored
    }
    func approve(requestID: String, username: String, password: String) async throws { approvals.increment() }
    func deny(requestID: String, reason: String?) async throws {}
}

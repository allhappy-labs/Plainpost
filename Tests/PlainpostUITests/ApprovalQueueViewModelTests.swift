import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport
@testable import PlainpostUI

final class ApprovalQueueViewModelTests: XCTestCase {
    /// Ledger Task 6: a failed pull to refresh stays visible on the approvals list until a
    /// refresh succeeds. Both refreshes run on the same view model (task-3-review Minor 7): a
    /// fresh, never-failed view model would also start with `refreshFailure == nil`, so testing
    /// the clear requires watching one view model's failure actually go away.
    @MainActor
    func testAFailedRefreshIsReportedUntilOneSucceeds() async {
        let viewModel = ApprovalQueueViewModel(queue: FlakyThenHealthyApprovalQueueForTests())
        do {
            try await viewModel.refresh()
            XCTFail("the first refresh fails")
        } catch {}
        XCTAssertEqual(viewModel.refreshFailure, "Couldn't refresh requests. The list may be out of date.")

        try? await viewModel.refresh()
        XCTAssertNil(viewModel.refreshFailure, "a later successful refresh clears the earlier failure")
    }

    @MainActor
    func testAPossiblySentApprovalNeverInvitesARetry() async throws {
        let viewModel = ApprovalQueueViewModel(queue: PossiblySentApprovalQueue(), items: [
            ApprovalQueueItemModel(id: "srq_1", agentName: "Agent", subject: "Offer", recipientSummary: "a@example.com",
                                   riskFlags: [], hasAttachments: false, status: "approved"),
        ])
        do {
            try await viewModel.approve(requestID: "srq_1", username: "", password: "")
            XCTFail("expected the approval to fail")
        } catch {}
        XCTAssertEqual(viewModel.statusMessage, "This message may have been sent. Check Sent before sending it again.")
        XCTAssertFalse(viewModel.statusMessage?.contains("Try again") ?? true)
        XCTAssertEqual(ApprovalStatusPresentation.title(for: "delivery_uncertain"), "May have been sent")
        XCTAssertEqual(ApprovalStatusPresentation.title(for: "failed"), "Failed")
    }

    @MainActor
    func testPendingItemCountOnlyIncludesPendingRequests() {
        let viewModel = ApprovalQueueViewModel(
            queue: PreviewApprovalQueueForTests(),
            items: [
                ApprovalQueueItemModel(
                    id: "pending",
                    agentName: "Agent",
                    subject: "Pending",
                    recipientSummary: "person@example.com",
                    riskFlags: [],
                    hasAttachments: false,
                    status: "pending"
                ),
                ApprovalQueueItemModel(
                    id: "sent",
                    agentName: "Agent",
                    subject: "Sent",
                    recipientSummary: "person@example.com",
                    riskFlags: [],
                    hasAttachments: false,
                    status: "sent"
                )
            ]
        )

        XCTAssertEqual(viewModel.pendingItemCount, 1)
    }

    @MainActor
    func testRefreshShowsPendingAgentSendRequestWithRiskDetails() async throws {
        let store = InMemoryMailStore()
        let draft = try store.createDraft(PlainpostFixtures.replyDraft, actor: PlainpostFixtures.codexActor)
        let request = try store.requestSend(draftID: draft.id, actor: PlainpostFixtures.codexActor, reason: "User asked me to reply")
        let viewModel = ApprovalQueueViewModel(queue: StoreMappedApprovalQueue(store: store))

        try await viewModel.refresh()

        XCTAssertEqual(viewModel.items.count, 1)
        XCTAssertEqual(viewModel.items[0].id, request.id.rawValue)
        XCTAssertEqual(viewModel.items[0].agentName, "codex")
        XCTAssertEqual(viewModel.items[0].subject, "Re: Availability")
        XCTAssertEqual(viewModel.items[0].recipientSummary, "alice@example.com")
        XCTAssertEqual(viewModel.items[0].riskFlags, ["agent_requested_send", "ai_generated_body"])
        XCTAssertFalse(viewModel.items[0].hasAttachments)
        XCTAssertFalse(viewModel.items[0].requiresAuthentication)
        XCTAssertEqual(viewModel.items[0].status, "pending")
        XCTAssertEqual(viewModel.items[0].reviewDetails?.from, "me@example.com")
        XCTAssertEqual(viewModel.items[0].reviewDetails?.to, ["alice@example.com"])
        XCTAssertEqual(viewModel.items[0].reviewDetails?.cc, [])
        XCTAssertEqual(viewModel.items[0].reviewDetails?.bcc, [])
        XCTAssertEqual(viewModel.items[0].reviewDetails?.bodyPlain, "Tuesday works for me.")
        XCTAssertEqual(viewModel.items[0].reviewDetails?.attachments, [])
        XCTAssertEqual(viewModel.items[0].reviewDetails?.requestReason, "User asked me to reply")
        XCTAssertEqual(viewModel.items[0].reviewDetails?.riskScore, request.riskScore)
    }

    @MainActor
    func testSuccessfulDenialLeavesPendingStateEvenWhenProjectionRefreshFails() async throws {
        let request = ApprovalQueueItemModel(
            id: "request",
            agentName: "Agent",
            subject: "Needs review",
            recipientSummary: "person@example.com",
            riskFlags: [],
            hasAttachments: false,
            status: "pending"
        )
        let viewModel = ApprovalQueueViewModel(
            queue: CompletedActionWithFailingRefreshQueue(),
            items: [request]
        )

        try await viewModel.deny(requestID: request.id, reason: nil)

        XCTAssertEqual(viewModel.items.first?.status, "denied")
        XCTAssertEqual(viewModel.pendingItemCount, 0)
        XCTAssertEqual(viewModel.statusMessage, "Declined “Needs review”. It won't be sent.")
    }

    @MainActor
    func testCancellationAtSynchronousReadReturnKeepsItemsAndErrorState() async {
        let cached = ApprovalQueueItemModel(id: "cached", agentName: "Agent", subject: "Cached",
                                            recipientSummary: "a@example.com", riskFlags: [],
                                            hasAttachments: false, status: "pending")
        for fails in [false, true] {
            let model = ApprovalQueueViewModel(queue: CancellingReadApprovalQueue(fails: fails), items: [cached])
            let refresh = Task { try? await model.refresh() }
            await refresh.value
            XCTAssertEqual(model.items.map(\.id), ["cached"])
            XCTAssertNil(model.statusMessage, "cancellation is not a new refresh error")
            XCTAssertFalse(model.isWorking)
        }
    }

    @MainActor
    func testRefreshFailureExposesSafeStatusAndEndsLoading() async {
        let viewModel = ApprovalQueueViewModel(queue: FailingApprovalQueueForTests())

        do {
            try await viewModel.refresh()
            XCTFail("Expected refresh to fail")
        } catch {
            XCTAssertEqual(error as? PlainpostError, .notFound("fixture failure"))
        }

        XCTAssertEqual(viewModel.statusMessage, "Couldn't refresh requests. The list may be out of date.")
        XCTAssertFalse(viewModel.isWorking)
    }

    @MainActor
    func testServiceMapsActualAttachmentAndRiskReviewDetails() async throws {
        let store = InMemoryMailStore()
        let draft = try store.createDraft(highRiskDraft(), actor: PlainpostFixtures.codexActor)
        let request = try store.requestSend(draftID: draft.id, actor: PlainpostFixtures.codexActor, reason: "Please send this")
        let viewModel = ApprovalQueueViewModel(
            queue: StoreMappedApprovalQueue(store: store)
        )

        try await viewModel.refresh()

        let details = try XCTUnwrap(viewModel.items.first?.reviewDetails)
        XCTAssertEqual(details.from, "me@example.com")
        XCTAssertEqual(details.to, ["alice@example.com"])
        XCTAssertEqual(details.bcc, ["finance@example.com"])
        XCTAssertEqual(details.bodyPlain, draft.bodyPlain)
        XCTAssertEqual(details.requestReason, "Please send this")
        XCTAssertEqual(details.riskScore, request.riskScore)
        XCTAssertEqual(
            details.attachments,
            [ApprovalQueueAttachmentModel(id: "att_wire", filename: "wire.txt", mimeType: "text/plain", byteCount: 12)]
        )
    }

    private func highRiskDraft() -> Draft {
        Draft(
            id: DraftID("drf_high_risk"),
            accountID: AccountID("acc_personal"),
            from: EmailAddress("me@example.com"),
            to: [EmailAddress("alice@example.com")],
            cc: [],
            bcc: [EmailAddress("finance@example.com")],
            subject: "Quarterly wire details",
            bodyPlain: "Please review the attachment at http://billing.example.test before sending.",
            createdBy: "codex",
            aiGenerated: true,
            sourceThreadID: nil,
            attachments: [
                DraftAttachment(
                    id: "att_wire",
                    filename: "wire.txt",
                    mimeType: "text/plain",
                    data: Data("wire details".utf8)
                )
            ]
        )
    }
}

private struct PossiblySentApprovalQueue: ApprovalQueueHandling {
    func items() throws -> [ApprovalQueueItemModel] {
        [ApprovalQueueItemModel(id: "srq_1", agentName: "Agent", subject: "Offer", recipientSummary: "a@example.com",
                                riskFlags: [], hasAttachments: false, status: "delivery_uncertain")]
    }
    func approve(requestID: String, username: String, password: String) async throws {
        throw PlainpostError.validationFailed("SMTP delivery may have crossed the server acceptance boundary. Review before retrying.")
    }
    func deny(requestID: String, reason: String?) async throws {}
}

private struct PreviewApprovalQueueForTests: ApprovalQueueHandling {
    func items() throws -> [ApprovalQueueItemModel] { [] }
    func approve(requestID: String, username: String, password: String) async throws {}
    func deny(requestID: String, reason: String?) async throws {}
}

/// Fails its first `items()` call and succeeds on every call after, so a test can watch one
/// view model's `refreshFailure` actually clear, not just compare it to a never-failed instance.
private final class FlakyThenHealthyApprovalQueueForTests: ApprovalQueueHandling, @unchecked Sendable {
    private let lock = NSLock()
    private var callCount = 0

    func items() throws -> [ApprovalQueueItemModel] {
        let count = lock.withLock { () -> Int in
            callCount += 1
            return callCount
        }
        if count == 1 {
            throw PlainpostError.notFound("fixture failure")
        }
        return []
    }
    func approve(requestID: String, username: String, password: String) async throws {}
    func deny(requestID: String, reason: String?) async throws {}
}

private struct FailingApprovalQueueForTests: ApprovalQueueHandling {
    func items() throws -> [ApprovalQueueItemModel] {
        throw PlainpostError.notFound("fixture failure")
    }

    func approve(requestID: String, username: String, password: String) async throws {
        throw PlainpostError.notFound("fixture failure")
    }

    func deny(requestID: String, reason: String?) async throws {
        throw PlainpostError.notFound("fixture failure")
    }
}

private struct CompletedActionWithFailingRefreshQueue: ApprovalQueueHandling {
    func items() throws -> [ApprovalQueueItemModel] {
        throw PlainpostError.notFound("projection temporarily unavailable")
    }

    func approve(requestID: String, username: String, password: String) async throws {}
    func deny(requestID: String, reason: String?) async throws {}
}

/// Cancellation happens synchronously at the admitted dependency's return boundary;
/// it deliberately does not pretend that cancellation interrupts the underlying read.
private struct CancellingReadApprovalQueue: ApprovalQueueHandling {
    let fails: Bool
    func items() throws -> [ApprovalQueueItemModel] {
        withUnsafeCurrentTask { $0?.cancel() }
        if fails { throw PlainpostError.notFound("cancelled fixture read") }
        return []
    }
    func approve(requestID: String, username: String, password: String) async throws {}
    func deny(requestID: String, reason: String?) async throws {}
}

/// Maps a store's send requests the way the apps' queue does (`ApprovalQueueItemModel.make`,
/// authentication at `ApprovalQueueAuthentication.riskScoreThreshold`); approving and denying
/// run through the mail core, not here.
private struct StoreMappedApprovalQueue: ApprovalQueueHandling, @unchecked Sendable {
    let store: InMemoryMailStore
    func items() throws -> [ApprovalQueueItemModel] {
        try store.approvalQueueRequests.map { request in
            ApprovalQueueItemModel.make(
                request: request, draft: try store.draft(id: request.draftID),
                requiresAuthentication: request.riskScore >= ApprovalQueueAuthentication.riskScoreThreshold
            )
        }
    }
    func approve(requestID _: String, username _: String, password _: String) async throws {}
    func deny(requestID _: String, reason _: String?) async throws {}
}

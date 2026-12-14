import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes
@testable import PlainpostUI
import XCTest

/// The shared scheduling client over the core's routed requests (CR-8), one for both apps: what it asks the core
/// for each kind of content, and how each outcome reads.
final class CoreScheduledMailClientTests: XCTestCase {
    private let account = AccountID("acc")
    private let due = Date(timeIntervalSince1970: 4_102_444_800.7)

    private final class Recorder: @unchecked Sendable {
        private let lock = NSLock()
        private var _sent: [CoreAPIV1.Request] = []
        var answer: @Sendable (CoreAPIV1.Request) throws -> CoreAPIV1.Result
        init(_ answer: @escaping @Sendable (CoreAPIV1.Request) throws -> CoreAPIV1.Result) { self.answer = answer }
        var sent: [CoreAPIV1.Request] { lock.withLock { _sent } }
        func record(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
            lock.withLock { _sent.append(request) }
            return try answer(request)
        }
    }

    private func client(_ recorder: Recorder) -> CoreScheduledMailClient {
        CoreScheduledMailClient { try recorder.record($0) }
    }

    private static func outcome(_ outcome: CoreAPIV1.MailScheduleOutcome, message: String? = nil) -> CoreAPIV1.Result {
        .scheduleMailResult(.init(outcome: outcome, route: outcome == .applied ? .node : nil, message: message))
    }

    func testEachContentIsItsKindsTarget() async throws {
        let recorder = Recorder { _ in Self.outcome(.applied) }
        let subject = client(recorder)
        try await subject.schedule(jobID: "s", content: .snooze(SnoozePayload(messageID: "m", subject: "Plans", sender: "Ada", manual: false,
                                                                              conversationKey: "c")), dueAt: due, accountID: account)
        try await subject.schedule(jobID: "r", content: .snooze(SnoozePayload(messageID: "m", subject: "Plans", sender: "Ada", manual: false,
                                                                              mode: .regardless)), dueAt: due, accountID: account)
        try await subject.schedule(jobID: "l", content: .send(ScheduledSendPayload(draftID: "d", to: ["a@x.test"], subject: "Hi", undoSend: true,
                                                                                  pin: NodeDraftPin(revision: "6", digest: "dg"))),
                                   dueAt: due, accountID: account)
        try await subject.schedule(jobID: "f", content: .followUp(FollowUpPayload(followUpID: "fu", draftID: "d", alerts: true, sent: false,
                                                                                 to: ["a@x.test"], subject: "Hi")), dueAt: due, accountID: account)
        guard recorder.sent.count == 4, case let .scheduleMail(snooze) = recorder.sent[0], case let .scheduleMail(remind) = recorder.sent[1],
              case let .scheduleMail(send) = recorder.sent[2], case let .scheduleMail(followUp) = recorder.sent[3] else {
            return XCTFail("four ScheduleMail requests, got \(recorder.sent)")
        }
        XCTAssertEqual(snooze.scheduleKind, .snooze)
        XCTAssertEqual(snooze.dueAt, 4_102_444_800, "whole seconds")
        XCTAssertEqual(snooze.target, .init(snooze: .init(messageID: "m", subject: "Plans", sender: "Ada", mode: .standard, conversationKey: "c")))
        XCTAssertEqual(remind.scheduleKind, .remind)
        XCTAssertEqual(remind.target.snooze?.mode, .regardless)
        XCTAssertEqual(send.scheduleKind, .sendLater)
        XCTAssertEqual(send.target, .init(send: .init(draftID: "d", to: ["a@x.test"], subject: "Hi", undoSend: true, draftDigest: "dg",
                                                      draftRevision: "6")))
        XCTAssertEqual(followUp.scheduleKind, .followUp)
        XCTAssertEqual(followUp.target, .init(followUp: .init(draftID: "d", followUpID: "fu", alerts: true, sent: false, to: ["a@x.test"],
                                                              subject: "Hi")))
    }

    /// Unsnooze: an update of the Node job, due now and marked manual, so no push is sent.
    func testUnsnoozeIsAManualUpdateAndAChangeOfTimeNamesTheKind() async throws {
        let recorder = Recorder { _ in Self.outcome(.applied) }
        let subject = client(recorder)
        try await subject.update(jobID: "s", dueAt: due, content: .snooze(SnoozePayload(messageID: "m", subject: "", sender: "", manual: true)),
                                 accountID: account)
        try await subject.update(jobID: "l", kind: .scheduledSend, dueAt: due, content: nil, accountID: account)
        try await subject.cancel(jobID: "f", kind: .followUp, accountID: account)
        guard case let .updateScheduledMail(manual) = recorder.sent[0], case let .updateScheduledMail(time) = recorder.sent[1],
              case let .cancelScheduledMail(cancel) = recorder.sent[2] else { return XCTFail("\(recorder.sent)") }
        XCTAssertEqual(manual.target?.snooze?.manual, true)
        XCTAssertEqual(manual.scheduleKind, .snooze)
        XCTAssertEqual(time.scheduleKind, .sendLater)
        XCTAssertNil(time.target)
        XCTAssertEqual(cancel.scheduleKind, .followUp)
    }

    func testEveryOutcomeOtherThanAppliedIsItsError() async {
        let cases: [(CoreAPIV1.MailScheduleOutcome, ScheduledMailError)] = [
            (.needsSync, .needsSync), (.nodeUnreachable, .nodeUnreachable), (.nodeLacksFeature, .nodeLacksFeature),
            (.rejected, .rejected), (.refused, .refused("Pick a later time.")), (.sendingLimitReached, .sendingLimitReached),
            (.hostedPaused, .hostedPaused), (.hostedSuspended, .hostedSuspended),
            (.unknown("later"), .nodeUnreachable),
        ]
        for (outcome, expected) in cases {
            let subject = client(Recorder { _ in Self.outcome(outcome, message: "Pick a later time.") })
            do {
                try await subject.cancel(jobID: "j", kind: .scheduledSend, accountID: account)
                XCTFail("\(outcome) didn't throw")
            } catch {
                XCTAssertEqual(error as? ScheduledMailError, expected, "\(outcome)")
            }
        }
    }

    /// A refusal by the core is definite (nothing was sent); anything else that throws may have landed.
    func testAThrownCallIsAnInvalidRequestOrNoAnswer() async {
        let refused = client(Recorder { _ in throw PlainpostError.validationFailed("too large") })
        do { try await refused.cancel(jobID: "j", kind: .followUp, accountID: account); XCTFail() } catch {
            XCTAssertEqual(error as? ScheduledMailError, .invalid)
        }
        struct ChannelDown: Error {}
        let down = client(Recorder { _ in throw ChannelDown() })
        do { try await down.cancel(jobID: "j", kind: .followUp, accountID: account); XCTFail() } catch {
            XCTAssertEqual(error as? ScheduledMailError, .nodeUnreachable)
        }
        do { _ = try await client(Recorder { _ in Self.outcome(.applied) }).jobs(kind: .bulkMail, accountID: account); XCTFail() } catch {
            XCTAssertEqual(error as? ScheduledMailError, .invalid, "bulk jobs aren't routed scheduling")
        }
    }

    /// Snoozes and reminders are one list here: two reads, merged in due order, each target read back.
    func testTheReminderListReadsSnoozesAndRemindersTogether() async throws {
        let recorder = Recorder { request in
            guard case let .scheduledMail(read) = request else { throw PlainpostError.notFound("") }
            let job: CoreAPIV1.ScheduledMailJob = read.scheduleKind == .snooze
                ? .init(jobID: "s", scheduleKind: .snooze, route: .node, dueAt: 200, state: "scheduled",
                        target: .init(snooze: .init(messageID: "m1", subject: "A", sender: "x", mode: .standard, manual: true)))
                : .init(jobID: "r", scheduleKind: .remind, route: .node, dueAt: 100, state: "failed", lateBySeconds: 3, lastError: "late",
                        target: .init(snooze: .init(messageID: "m2", subject: "B", sender: "y", mode: .ifNoReply, conversationKey: "c2")))
            return .scheduledMailResult(.init(outcome: .applied, route: .node, jobs: [job]))
        }
        let jobs = try await client(recorder).jobs(kind: .snoozeReturn, accountID: account)
        XCTAssertEqual(jobs.map(\.jobID), ["r", "s"])
        XCTAssertEqual(jobs[0].content.snooze, SnoozePayload(messageID: "m2", subject: "B", sender: "y", manual: false, mode: .ifNoReply,
                                                             conversationKey: "c2"))
        XCTAssertEqual(jobs[0].lastError, "late")
        XCTAssertEqual(jobs[1].content.snooze?.manual, true, "an Unsnoozed job reads back manual, so the list leaves it out")
    }

    func testAFollowUpTheNodeParkedReadsBackDue() async throws {
        let recorder = Recorder { _ in
            .scheduledMailResult(.init(outcome: .applied, route: .node, jobs: [
                .init(jobID: "f", scheduleKind: .followUp, route: .node, dueAt: 100, state: "scheduled",
                      target: .init(followUp: .init(draftID: "d", followUpID: "fu", alerts: true, sent: true, to: [], subject: "S", due: true))),
            ]))
        }
        let job = try await client(recorder).jobs(kind: .followUp, accountID: account).first
        XCTAssertEqual(job?.content.followUp, FollowUpPayload(followUpID: "fu", draftID: "d", alerts: true, sent: true, to: [], subject: "S",
                                                              due: true))
    }

    func testAListingThatCantReachTheNodeSaysSo() async {
        let subject = client(Recorder { _ in .scheduledMailResult(.init(outcome: .nodeUnreachable, jobs: [])) })
        do { _ = try await subject.jobs(kind: .scheduledSend, accountID: account); XCTFail() } catch {
            XCTAssertEqual(error as? ScheduledMailError, .nodeUnreachable)
        }
    }
}

/// The outcome→copy table, one presenter for both apps (`ScheduleAvailabilityCopy`).
@MainActor
final class ScheduleAvailabilityCopyTests: XCTestCase {
    func testEachOutcomeReadsTheSameOnBothApps() {
        let wording = NodeWording.current
        XCTAssertEqual(ScheduleAvailabilityCopy.message(for: .nodeUnreachable, feature: .remindMe), SyncNodeFeatureAvailability.unreachableReason)
        XCTAssertEqual(ScheduleAvailabilityCopy.message(for: .needsSync, feature: .sendLater),
                       "Send Later needs an account on \(RemindMeFeature.directAccountNeeds()).")
        XCTAssertEqual(ScheduleAvailabilityCopy.message(for: .needsSync, feature: .followUps),
                       "Follow-up reminders need an account on \(RemindMeFeature.directAccountNeeds()).")
        XCTAssertEqual(ScheduleAvailabilityCopy.message(for: .nodeLacksFeature, feature: .sendLater), "Your server needs an update for Send Later.")
        XCTAssertEqual(ScheduleAvailabilityCopy.message(for: .rejected, feature: .remindMe), "A reminder can't be set on this conversation now.")
        XCTAssertEqual(ScheduleAvailabilityCopy.message(for: .rejected, feature: .sendLater),
                       "Couldn't schedule this message. Check the send and reminder times.")
        XCTAssertEqual(ScheduleAvailabilityCopy.message(for: .refused("That time has passed."), feature: .sendLater), "That time has passed.")
        XCTAssertEqual(ScheduleAvailabilityCopy.message(for: .refused(""), feature: .remindMe), ScheduleAvailabilityCopy.reminderRefused)
        XCTAssertEqual(ScheduleAvailabilityCopy.message(for: .sendingLimitReached, feature: .remindMe), ScheduleAvailabilityCopy.reminderRefused,
                       "a reminder never meets the sending cap")
        XCTAssertEqual(ScheduleAvailabilityCopy.message(for: .hostedPaused, feature: .sendLater), PlainpostSyncCopy.paused)
        XCTAssertEqual(ScheduleAvailabilityCopy.message(for: .hostedSuspended, feature: .remindMe), PlainpostSyncCopy.accountSuspended)
        XCTAssertEqual(ScheduleAvailabilityCopy.message(for: .invalid, feature: .remindMe),
                       "\(wording.yourNameCapitalized) couldn't set that reminder. Try again.")
        XCTAssertEqual(ScheduleAvailabilityCopy.message(for: .invalid, feature: .sendLater), "\(wording.yourNameCapitalized) couldn't do that. Try again.")
    }
}

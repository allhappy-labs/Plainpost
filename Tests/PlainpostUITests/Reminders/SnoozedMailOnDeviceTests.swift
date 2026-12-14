import Combine
import Foundation
@testable import PlainpostCore
import PlainpostProtocolTypes
@testable import PlainpostDB
@testable import PlainpostUI
import XCTest

/// A Direct account's reminders as this device's core holds them, for `SnoozedMailModelOnDeviceTests`.
@MainActor
final class FakeDirectReminderJobs: DirectReminderJobs {
    var onDevice: Set<AccountID>
    private(set) var live: [String: DirectReminder] = [:]
    private(set) var calls: [String] = []
    var scheduleError: DirectReminderScheduleError?
    var cancelAnswer: DirectReminderCancel?
    var readFails = false
    /// `supersede`'s unanswered old jobs, as `CoreDirectReminderJobs` keeps them.
    private(set) var superseded: Set<String> = []

    init(onDevice: Set<AccountID>) {
        self.onDevice = onDevice
    }

    func runsOnDevice(_ accountID: AccountID) -> Bool { onDevice.contains(accountID) }

    func schedule(jobID: String, target: SnoozeTarget, dueAt: Date, mode: ReminderMode) async throws(DirectReminderScheduleError) -> DirectReminder {
        calls.append("schedule \(jobID) \(target.messageID.rawValue) \(mode.rawValue)")
        if let scheduleError { throw scheduleError }
        let reminder = DirectReminder(jobID: jobID, accountID: target.accountID, messageID: target.messageID, subject: target.subject,
                                      sender: target.sender, dueAt: dueAt, mode: mode, conversationKey: target.knownConversationKey)
        live[jobID] = reminder
        return reminder
    }

    func cancel(jobID: String) async -> DirectReminderCancel {
        calls.append("cancel \(jobID)")
        if let cancelAnswer { return cancelAnswer }
        return live.removeValue(forKey: jobID) == nil ? .ended : .cancelled
    }

    func reminders(accountID: AccountID?) throws -> [DirectReminder] {
        if readFails { throw CoreReadBoundaryError.noCoreReader(function: "snoozedMessages") }
        return live.values.filter { (accountID == nil || $0.accountID == accountID) && !superseded.contains($0.jobID) }
            .sorted { $0.dueAt < $1.dueAt }
    }

    func supersede(jobID: String) async -> DirectReminderCancel {
        let answer = await cancel(jobID: jobID)
        if answer == .noAnswer { superseded.insert(jobID) }
        return answer
    }

    func retrySuperseded() async {
        if !superseded.isEmpty { calls.append("retry \(superseded.sorted())") }
        for jobID in superseded.sorted() where await cancel(jobID: jobID) != .noAnswer { superseded.remove(jobID) }
    }

    /// The core ended it by itself (a reply woke it, its time came).
    func end(_ jobID: String) { live[jobID] = nil }
}

/// Decision 19 on both apps (P6-d1s): a Direct account's Remind Me runs on this device's core, through the same
/// model as a Sync Node's, and says it comes back on this device.
@MainActor
final class SnoozedMailModelOnDeviceTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_792_400_000)
    private let direct = AccountID("acc_direct")
    private let node = AccountID("acc_node")
    private var nodeAvailability: SyncNodeFeatureAvailability = .available

    private func model(_ jobs: FakeDirectReminderJobs, center: FakeReminderNotificationCenter = FakeReminderNotificationCenter(),
                       scheduling: FakeNodeSchedulingClient = FakeNodeSchedulingClient()) -> SnoozedMailModel {
        var next = 0
        let gate = PerAccountFeatureGate { [unowned self, unowned jobs] feature, account in
            if account == self.node { return self.nodeAvailability }
            // The core's answer for a Direct account (feature-availability-v1): Remind Me on this device.
            return feature == .snooze && jobs.runsOnDevice(account) ? .availableOnDevice : .hidden
        }
        return SnoozedMailModel(
            scheduling: scheduling, gate: gate,
            accounts: { [direct, node] in [direct, node] },
            target: { messageID, accountID in SnoozeTarget(messageID: messageID, accountID: accountID, subject: "Plans", sender: "Ada") },
            now: { [now] in now }, makeID: { next += 1; return "job-\(next)" },
            calendar: Calendar(identifier: .gregorian), locale: Locale(identifier: "en_GB"),
            direct: jobs,
            notifier: LocalReminderNotifier(center: center, now: { [now] in now })
        )
    }

    private func plans(_ id: String = "m1", conversation: String? = "conv-1") -> SnoozeTarget {
        SnoozeTarget(messageID: MessageID(id), accountID: direct, subject: "Plans", sender: "Ada", conversationKey: conversation)
    }

    private func time(_ date: Date) -> String {
        TimePresetResolver.trailingText(for: date, now: now, calendar: Calendar(identifier: .gregorian), locale: Locale(identifier: "en_GB"))
    }

    func testRemindMeOnADirectAccountSchedulesOnTheDeviceAndSaysSo() async throws {
        let jobs = FakeDirectReminderJobs(onDevice: [direct])
        let center = FakeReminderNotificationCenter()
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(jobs, center: center, scheduling: scheduling)
        XCTAssertEqual(subject.availability(for: direct), .availableOnDevice)
        XCTAssertTrue(subject.isOnDevice(direct))

        let wake = now.addingTimeInterval(3_600)
        let result = await subject.remind([plans()], until: wake, mode: .ifNoReply)
        XCTAssertEqual(result.accepted, [plans()])
        XCTAssertEqual(jobs.calls, ["schedule job-1 m1 if_no_reply"])
        let nodeCalls = await scheduling.calls
        XCTAssertTrue(nodeCalls.isEmpty, "nothing goes to a Node")
        XCTAssertEqual(subject.notice?.title, "Reminder set for \(time(wake)). Comes back on this device.")
        XCTAssertEqual(subject.notice?.undo, .unsnooze([ReminderJob(jobID: "job-1", accountID: direct)]))
        XCTAssertEqual(subject.rows.map(\.jobID), ["job-1"])
        XCTAssertEqual(subject.rows.first?.mode, .ifNoReply)
        XCTAssertEqual(subject.rows.first?.conversationKey, "conv-1")
        XCTAssertEqual(center.pending["reminder-return-job-1"]?.date, wake, "its alert at its time")
    }

    func testThePickerSaysItComesBackOnThisDevice() async throws {
        let jobs = FakeDirectReminderJobs(onDevice: [direct])
        let subject = model(jobs)
        XCTAssertEqual(subject.makePicker(for: [plans()]).header, "Comes back on this device")
        XCTAssertNil(subject.makePicker(for: [SnoozeTarget(messageID: MessageID("n1"), accountID: node, subject: "", sender: "")]).header,
                     "a Node reminder comes back on every device")
        let wake = now.addingTimeInterval(3_600)
        await subject.remind([plans()], until: wake, mode: .standard)
        XCTAssertEqual(subject.makePicker(for: [plans()]).header, "Comes back \(time(wake)) on this device")
    }

    func testUnsnoozeCancelsTheJobAndItsAlert() async throws {
        let jobs = FakeDirectReminderJobs(onDevice: [direct])
        let center = FakeReminderNotificationCenter()
        let subject = model(jobs, center: center)
        await subject.remind([plans()], until: now.addingTimeInterval(3_600), mode: .standard)
        await subject.unsnooze(try XCTUnwrap(subject.rows.first))
        XCTAssertEqual(jobs.calls.last, "cancel job-1")
        XCTAssertTrue(subject.rows.isEmpty)
        XCTAssertNil(center.pending["reminder-return-job-1"])
        XCTAssertNil(subject.errorMessage)
    }

    func testUndoCancelsTheNewReminder() async throws {
        let jobs = FakeDirectReminderJobs(onDevice: [direct])
        let center = FakeReminderNotificationCenter()
        let subject = model(jobs, center: center)
        await subject.remind([plans()], until: now.addingTimeInterval(3_600), mode: .standard)
        await subject.undo(try XCTUnwrap(subject.notice))
        XCTAssertEqual(jobs.calls, ["schedule job-1 m1 standard", "cancel job-1"])
        XCTAssertTrue(subject.rows.isEmpty)
        XCTAssertTrue(center.pending.isEmpty)
    }

    func testChangeTimeSchedulesTheNewJobThenCancelsTheOld() async throws {
        let jobs = FakeDirectReminderJobs(onDevice: [direct])
        let center = FakeReminderNotificationCenter()
        let subject = model(jobs, center: center)
        await subject.remind([plans()], until: now.addingTimeInterval(3_600), mode: .regardless)
        let later = now.addingTimeInterval(7_200)
        await subject.changeTime(try XCTUnwrap(subject.rows.first), to: later)
        XCTAssertEqual(jobs.calls, ["schedule job-1 m1 regardless", "schedule job-2 m1 regardless", "cancel job-1"],
                       "the conversation stays hidden between the two")
        XCTAssertEqual(subject.rows.map(\.jobID), ["job-2"])
        XCTAssertEqual(subject.rows.first?.wakeAt, later)
        XCTAssertEqual(Set(center.pending.keys), ["reminder-return-job-2"])
        XCTAssertNil(subject.errorMessage)
    }

    /// The old job's cancel goes unanswered: one reminder listed and one alert, and the old job is cancelled again
    /// at the next listing.
    func testChangeTimeWhoseCancelIsUnansweredShowsAndAlertsOnlyTheNewTime() async throws {
        let jobs = FakeDirectReminderJobs(onDevice: [direct])
        let center = FakeReminderNotificationCenter()
        let subject = model(jobs, center: center)
        await subject.remind([plans()], until: now.addingTimeInterval(3_600), mode: .standard)
        jobs.cancelAnswer = .noAnswer
        await subject.changeTime(try XCTUnwrap(subject.rows.first), to: now.addingTimeInterval(7_200))
        XCTAssertEqual(subject.rows.map(\.jobID), ["job-2"])
        XCTAssertEqual(Set(center.pending.keys), ["reminder-return-job-2"], "the old time's alert went")

        await subject.reload()
        XCTAssertEqual(subject.rows.map(\.jobID), ["job-2"], "still on in the core, yet not listed")
        XCTAssertEqual(Set(center.pending.keys), ["reminder-return-job-2"], "nor alerted again by the listing's reconcile")

        jobs.cancelAnswer = nil
        await subject.reload()
        XCTAssertTrue(jobs.calls.suffix(2).elementsEqual(["retry [\"job-1\"]", "cancel job-1"]), "\(jobs.calls)")
        XCTAssertTrue(jobs.superseded.isEmpty)
        XCTAssertEqual(try jobs.reminders(accountID: direct).map(\.jobID), ["job-2"])
    }

    func testANewPickOnAConversationWithAReminderMovesItAndUndoPutsItBack() async throws {
        let jobs = FakeDirectReminderJobs(onDevice: [direct])
        let subject = model(jobs)
        let first = now.addingTimeInterval(3_600)
        await subject.remind([plans()], until: first, mode: .standard)
        await subject.remind([plans("m2")], until: now.addingTimeInterval(7_200), mode: .standard)
        XCTAssertEqual(subject.rows.map(\.jobID), ["job-2"], "one reminder per conversation")
        XCTAssertEqual(subject.notice?.undo, .unsnooze([ReminderJob(jobID: "job-2", accountID: direct,
                                                                    previous: PreviousReminderTime(dueAt: first, payload: nil, mode: .standard))]))
        await subject.undo(try XCTUnwrap(subject.notice))
        XCTAssertEqual(subject.rows.map(\.wakeAt), [first], "back at its old time")
        XCTAssertEqual(jobs.live.count, 1)
    }

    func testRefusalsSayWhy() async {
        let jobs = FakeDirectReminderJobs(onDevice: [direct])
        let subject = model(jobs)
        jobs.scheduleError = .notStored
        await subject.remind([plans()], until: now.addingTimeInterval(60), mode: .standard)
        XCTAssertEqual(subject.notice?.title, "This conversation hasn't synced yet. Try again in a moment.")
        jobs.scheduleError = .refused
        await subject.remind([plans()], until: now.addingTimeInterval(60), mode: .standard)
        XCTAssertEqual(subject.notice?.title, "A reminder can't be set on this conversation now.")
        jobs.scheduleError = .noAnswer
        await subject.remind([plans()], until: now.addingTimeInterval(60), mode: .standard)
        XCTAssertEqual(subject.notice?.title, "Couldn't set that reminder. Try again.")
        jobs.scheduleError = nil
        await subject.remind([plans()], until: now.addingTimeInterval(-60), mode: .standard)
        XCTAssertEqual(subject.notice?.title, "That time has passed. Pick another.")
        XCTAssertTrue(subject.rows.isEmpty)
    }

    func testAnUnsnoozeWithoutAnAnswerSaysSoAndOneComingBackSaysThat() async throws {
        let jobs = FakeDirectReminderJobs(onDevice: [direct])
        let subject = model(jobs)
        await subject.remind([plans()], until: now.addingTimeInterval(3_600), mode: .standard)
        let row = try XCTUnwrap(subject.rows.first)
        jobs.cancelAnswer = .noAnswer
        await subject.unsnooze(row)
        XCTAssertEqual(subject.errorMessage, "Couldn't remove this reminder. It may already be coming back.")
        jobs.cancelAnswer = .running
        await subject.unsnooze(row)
        XCTAssertEqual(subject.notice?.title, "This conversation is already coming back to your Inbox.")
    }

    func testTheListIsReadFromTheDeviceAndTheAlertsFollowIt() async throws {
        let jobs = FakeDirectReminderJobs(onDevice: [direct])
        let center = FakeReminderNotificationCenter()
        let subject = model(jobs, center: center)
        await subject.remind([plans()], until: now.addingTimeInterval(3_600), mode: .standard)
        await subject.remind([plans("m9", conversation: "conv-9")], until: now.addingTimeInterval(7_200), mode: .standard)
        jobs.end("job-1") // a reply woke it while this app didn't hear
        await subject.reload()
        XCTAssertEqual(subject.rows.map(\.jobID), ["job-2"])
        XCTAssertEqual(Set(center.pending.keys), ["reminder-return-job-2"], "the ended one's alert goes")
        XCTAssertNil(subject.listingError)

        jobs.readFails = true
        await subject.reload()
        XCTAssertEqual(subject.rows.map(\.jobID), ["job-2"], "kept while it can't be read")
        XCTAssertEqual(subject.listingError, "Couldn't read the reminders on this device.")
        XCTAssertEqual(Set(center.pending.keys), ["reminder-return-job-2"], "nothing removed on a failed read")
    }

    func testRowsOnTheDeviceOfferTheirActions() async throws {
        let jobs = FakeDirectReminderJobs(onDevice: [direct])
        let subject = model(jobs)
        await subject.remind([plans()], until: now.addingTimeInterval(3_600), mode: .standard)
        let state = SnoozedRowActionsState(row: try XCTUnwrap(subject.rows.first), availability: subject.availability(for: direct))
        XCTAssertEqual(state.actions, [.unsnooze, .changeTime])
        XCTAssertTrue(state.isEnabled(.unsnooze))
        XCTAssertTrue(state.isEnabled(.changeTime))
    }

    func testADirectAccountWhoseDeviceCantRunItStaysHidden() async {
        let jobs = FakeDirectReminderJobs(onDevice: [])
        let subject = model(jobs)
        XCTAssertEqual(subject.availability(for: direct), .hidden)
        await subject.remind([plans()], until: now.addingTimeInterval(60), mode: .standard)
        XCTAssertTrue(jobs.calls.isEmpty)
        XCTAssertEqual(subject.notice?.title, "Remind Me isn't available for this account.")
    }

    func testAMixedBatchRunsEachWhereItLives() async throws {
        let jobs = FakeDirectReminderJobs(onDevice: [direct])
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(jobs, scheduling: scheduling)
        let nodeTarget = SnoozeTarget(messageID: MessageID("n1"), accountID: node, subject: "Trip", sender: "Bo")
        await subject.remind([plans(), nodeTarget], until: now.addingTimeInterval(3_600), mode: .standard)
        XCTAssertEqual(jobs.calls, ["schedule job-1 m1 standard"])
        let nodeJob = await scheduling.job("job-2")
        XCTAssertNotNil(nodeJob)
        XCTAssertEqual(subject.notice?.title, "2 reminders set", "not all on this device: no device line")
        XCTAssertEqual(Set(subject.rows.map(\.jobID)), ["job-1", "job-2"])
    }
}

/// The route and the gate for a Direct account (P6-d1s).
@MainActor
final class DirectRemindMeRouteTests: XCTestCase {
    private let account = AccountID("acc")

    func testRemindMeOnTheDeviceOpensThePickerAndTheOthersKeepTheSheet() {
        let route = RemindMeRoute.resolve(feature: .remindMe, answer: .availableOnDevice, accountEmail: "ada@example.test", isHosted: false)
        XCTAssertEqual(route, .picker)
        XCTAssertNil(NeedsPlainpostSyncCopy(route: route), "no sheet")
        for feature in [RemindMeFeature.sendLater, .followUps] {
            // The iPhone's (and, until CR-12, the Mac's) answer for a Direct account's Send Later and follow-ups.
            XCTAssertEqual(RemindMeRoute.resolve(feature: feature, answer: .hidden(.needsSync, definite: true),
                                                 accountEmail: "ada@example.test", isHosted: false),
                           .needsSync(feature), "\(feature) keeps the Needs Plainpost Sync sheet")
        }
    }

    /// The gate asks the core and keeps its answer: on the device for a Direct account's Remind Me, its Node for a
    /// Node account, a failed read hidden and never definite.
    func testTheGateReadsTheCoresAnswers() {
        var failing = false
        let gate = SyncNodeFeatureGate(answers: { [account] accountID, _ in
            if failing { throw CancellationError() }
            let onDevice = accountID == account
            return SyncNodeFeature.allCases.map { feature in
                CoreAPIV1.FeatureAnswer(
                    accountID: accountID.rawValue, feature: feature.coreFeature,
                    state: onDevice ? (feature == .snooze ? .availableOnDevice : .hidden) : .available,
                    reason: onDevice && feature != .snooze ? .needsSync : nil, definite: onDevice && feature != .snooze ? true : nil)
            }
        }, reloadInterval: 0)
        XCTAssertEqual(gate.availability(of: .snooze, for: account), .availableOnDevice)
        XCTAssertFalse(gate.isDefinitelyHidden(.snooze, for: account))
        XCTAssertEqual(gate.availability(of: .scheduledSend, for: account), .hidden)
        XCTAssertTrue(gate.isDefinitelyHidden(.scheduledSend, for: account))
        XCTAssertEqual(gate.availability(of: .snooze, for: AccountID("acc_node")), .available, "a Node account stays on its Node")
        failing = true
        XCTAssertEqual(gate.answer(of: .snooze, for: account), .checkFailed, "a failed read isn't known to be Direct")
        XCTAssertFalse(gate.isDefinitelyHidden(.scheduledSend, for: account))
    }
}

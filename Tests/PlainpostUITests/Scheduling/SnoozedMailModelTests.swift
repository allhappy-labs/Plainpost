import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

@MainActor
final class SnoozedMailModelTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_792_400_000)
    private let node = AccountID("acc_node")
    private let direct = AccountID("acc_direct")
    private var availability: [AccountID: SyncNodeFeatureAvailability] = [:]

    private func model(_ scheduling: any ScheduledMailClient, gate: (any SyncNodeFeatureGating)? = nil,
                       seen: InMemorySnoozeFailureSeenStore = InMemorySnoozeFailureSeenStore()) -> SnoozedMailModel {
        availability = [node: .available, direct: .hidden]
        var next = 0
        return SnoozedMailModel(
            scheduling: scheduling,
            gate: gate ?? PerAccountFeatureGate { [unowned self] _, account in self.availability[account] ?? .hidden },
            accounts: { [node, direct] in [node, direct] },
            target: { messageID, accountID in SnoozeTarget(messageID: messageID, accountID: accountID, subject: "Plans", sender: "Ada") },
            now: { [now] in now }, makeID: { next += 1; return "sjob-\(next)" },
            calendar: Calendar(identifier: .gregorian), locale: Locale(identifier: "en_GB"),
            seenFailures: seen
        )
    }

    private func time(_ date: Date) -> String {
        TimePresetResolver.trailingText(for: date, now: now, calendar: Calendar(identifier: .gregorian), locale: Locale(identifier: "en_GB"))
    }

    private func plans(_ id: String = "m2") -> SnoozeTarget {
        SnoozeTarget(messageID: MessageID(id), accountID: node, subject: "Plans", sender: "Ada")
    }

    func testSnoozeShowsTheToastAndTheRow() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        subject.requestedTargets = [plans()]
        let snoozed = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        XCTAssertTrue(snoozed)
        XCTAssertEqual(subject.requestedTargets, [], "the picker closes")
        let listedJob = await scheduling.job("sjob-1")
        let job = try XCTUnwrap(listedJob)
        XCTAssertEqual(job.kind, .snoozeReturn)
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: job.payload),
                       SnoozePayload(messageID: "m2", subject: "Plans", sender: "Ada", manual: false))
        XCTAssertTrue(subject.notice?.title.hasPrefix("Reminder set for ") == true)
        XCTAssertEqual(subject.notice?.undo, .unsnooze([ReminderJob(jobID: "sjob-1", accountID: node)]))
        XCTAssertEqual(subject.rows.map(\.jobID), ["sjob-1"])
        XCTAssertTrue(subject.untilText(try XCTUnwrap(subject.rows.first)).hasPrefix("Until "))
        XCTAssertNil(subject.errorMessage)
    }

    func testUndoAndUnsnoozeReturnNowWithoutAPush() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        await subject.undo(try XCTUnwrap(subject.notice))
        let listedJob = await scheduling.job("sjob-1")
        let job = try XCTUnwrap(listedJob)
        XCTAssertEqual(job.dueAt, now, "Unsnooze makes the return due now")
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: job.payload),
                       SnoozePayload(messageID: "m2", subject: "Plans", sender: "Ada", manual: true), "no push")
        XCTAssertEqual(job.state, "scheduled", "never cancel: cancel would leave the mail in the folder")
        XCTAssertNil(subject.notice)
        XCTAssertTrue(subject.rows.isEmpty, "a conversation on its way back isn't listed as snoozed")

        _ = await subject.snooze(plans("m3"), until: now.addingTimeInterval(3_600))
        await subject.unsnooze(try XCTUnwrap(subject.rows.first))
        let listedSecond = await scheduling.job("sjob-2")
        let second = try XCTUnwrap(listedSecond)
        XCTAssertEqual(second.dueAt, now)
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: second.payload)?.manual, true)
        XCTAssertTrue(subject.rows.isEmpty)
        XCTAssertNil(subject.errorMessage)
        let calls = await scheduling.calls
        XCTAssertFalse(calls.contains { $0.hasPrefix("cancel") })
    }

    func testChangeTimeAndPastTimes() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        await subject.changeTime(try XCTUnwrap(subject.rows.first), to: now.addingTimeInterval(7_200))
        let job = await scheduling.job("sjob-1")
        XCTAssertEqual(job?.dueAt, now.addingTimeInterval(7_200))
        XCTAssertEqual(subject.rows.first?.wakeAt, now.addingTimeInterval(7_200))
        let refused = await subject.snooze(SnoozeTarget(messageID: MessageID("m3"), accountID: node, subject: "", sender: ""), until: now)
        XCTAssertFalse(refused)
        XCTAssertEqual(subject.errorMessage, "That time has passed. Pick another.")
        await subject.changeTime(try XCTUnwrap(subject.rows.first), to: now.addingTimeInterval(-60))
        XCTAssertEqual(subject.errorMessage, "That time has passed. Pick another.")
        let moved = await scheduling.job("sjob-1")
        XCTAssertEqual(moved?.dueAt, now.addingTimeInterval(7_200), "a past time changes nothing")
    }

    func testSnoozeIsHiddenForDirectAndRefusedInFallback() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        XCTAssertEqual(subject.availability(for: direct), .hidden)
        let onDirect = await subject.snooze(SnoozeTarget(messageID: MessageID("d1"), accountID: direct, subject: "", sender: ""),
                                            until: now.addingTimeInterval(60))
        XCTAssertFalse(onDirect)

        _ = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        let row = try XCTUnwrap(subject.rows.first)
        let toast = try XCTUnwrap(subject.notice)
        let before = await scheduling.calls

        availability[node] = .unavailable(reason: "Your own server isn't reachable")
        let snoozed = await subject.snooze(SnoozeTarget(messageID: MessageID("m3"), accountID: node, subject: "", sender: ""), until: now.addingTimeInterval(60))
        XCTAssertFalse(snoozed)
        XCTAssertEqual(subject.errorMessage, "Your own server isn't reachable")
        XCTAssertEqual(subject.notice?.title, "Your own server isn't reachable", "said in the toast: a menu has nowhere else to say it")
        await subject.changeTime(row, to: now.addingTimeInterval(7_200))
        XCTAssertEqual(subject.errorMessage, "Your own server isn't reachable")
        await subject.unsnooze(row)
        XCTAssertEqual(subject.errorMessage, "Your own server isn't reachable")
        await subject.undo(toast)
        XCTAssertEqual(subject.notice?.title, "Couldn't undo. Your own server isn't reachable. Remove it in Reminders.")
        let after = await scheduling.calls
        XCTAssertEqual(after, before, "nothing is queued or sent")
        let stored = await scheduling.stored
        XCTAssertEqual(Array(stored.keys), ["sjob-1"])
        XCTAssertEqual(stored["sjob-1"]?.job.dueAt, now.addingTimeInterval(3_600))
    }

    func testRemindMeRefusedWhilePausedOffersActions() async {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.pauseSchedules()
        let subject = model(scheduling)
        let refusal = expectation(forNotification: PlainpostSyncPausedRefusal.notification, object: nil)
        let snoozed = await subject.snooze(plans(), until: now.addingTimeInterval(60))
        XCTAssertFalse(snoozed)
        XCTAssertEqual(subject.errorMessage, "Plainpost Sync is paused.")
        XCTAssertTrue(subject.rows.isEmpty, "nothing is held: the Node answered")
        await fulfillment(of: [refusal], timeout: 1)
    }

    func testRemindMeRefusedWhileSuspendedSaysSo() async {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.suspendSchedules()
        let subject = model(scheduling)
        let refusal = expectation(forNotification: PlainpostSyncPausedRefusal.notification, object: nil)
        let snoozed = await subject.snooze(plans(), until: now.addingTimeInterval(60))
        XCTAssertFalse(snoozed)
        XCTAssertEqual(subject.errorMessage, "Plainpost Sync is turned off for this account. Email support@plainpost.dev.")
        await fulfillment(of: [refusal], timeout: 1)
    }

    func testANodeRefusalReachesTheUser() async {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.refuseSchedules(of: .snoozeReturn)
        let subject = model(scheduling)
        let snoozed = await subject.snooze(plans(), until: now.addingTimeInterval(60))
        XCTAssertFalse(snoozed)
        XCTAssertEqual(subject.errorMessage, "A reminder can't be set on this conversation now.", "the Node gives no reason: generic copy, never \"unreachable\"")
        XCTAssertEqual(subject.notice?.title, "A reminder can't be set on this conversation now.")
        XCTAssertNil(subject.notice?.undo)
        XCTAssertTrue(subject.rows.isEmpty)
    }

    func testAnUnansweredSnoozeIsHeldThenSentAgainUnchanged() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.setUnreachable(true)
        let subject = model(scheduling)
        let snoozed = await subject.snooze(plans(), until: now.addingTimeInterval(60))
        XCTAssertFalse(snoozed)
        XCTAssertEqual(subject.errorMessage,
                       "Your own server didn't answer. This conversation may already have a reminder. If it's not in your Inbox, it comes back at \(time(now.addingTimeInterval(60))).")
        XCTAssertNil(subject.notice?.undo, "no Undo for a snooze the Node never confirmed")
        let held = try XCTUnwrap(subject.rows.first)
        XCTAssertFalse(held.isConfirmed, "held as maybe snoozed")
        XCTAssertEqual(held.wakeAt, now.addingTimeInterval(60))
        subject.dismissNotice() // the toast that said so

        await subject.reload()
        XCTAssertEqual(subject.rows.map(\.isConfirmed), [false], "a listing that fails settles nothing")
        XCTAssertEqual(subject.errorMessage, "Your own server isn't reachable")

        // The Node doesn't list it: the identical schedule goes again, and the Node's answer settles it.
        await scheduling.setUnreachable(false)
        await subject.reload()
        XCTAssertEqual(subject.rows.map(\.jobID), ["sjob-1"])
        XCTAssertEqual(subject.rows.map(\.isConfirmed), [true])
        XCTAssertNil(subject.notice)
        XCTAssertNil(subject.errorMessage)
        let calls = await scheduling.calls
        XCTAssertEqual(calls, ["schedule snooze_return sjob-1", "schedule snooze_return sjob-1"])
        let job = await scheduling.job("sjob-1")
        XCTAssertEqual(job?.dueAt, now.addingTimeInterval(60))
        XCTAssertEqual(job.flatMap { ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: $0.payload) },
                       SnoozePayload(messageID: "m2", subject: "Plans", sender: "Ada", manual: false))
    }

    func testAHeldSnoozeTheNodeRefusesWhenSentAgainWasntSnoozed() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.setUnreachable(true)
        let subject = model(scheduling)
        _ = await subject.snooze(plans(), until: now.addingTimeInterval(60))
        subject.dismissNotice()
        await scheduling.setUnreachable(false)
        await scheduling.refuseSchedules(of: .snoozeReturn)
        await subject.reload()
        XCTAssertTrue(subject.rows.isEmpty)
        XCTAssertEqual(subject.notice?.title, "A reminder wasn't set. The conversation is still in your Inbox.")
    }

    func testAScheduleTheNodeTakesAfterTheFirstReloadIsNeverSnoozedTwice() async throws {
        let fake = FakeNodeSchedulingClient()
        let scheduling = ScriptedScheduling(fake)
        await scheduling.holdTheNextScheduleAnswer()
        let subject = model(scheduling)
        let first = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        XCTAssertFalse(first)
        subject.dismissNotice()

        // Still pending on the Node: not listed, and the identical schedule gets no answer either.
        await subject.reload()
        XCTAssertEqual(subject.rows.map(\.isConfirmed), [false], "an unanswered schedule settles nothing")
        XCTAssertNil(subject.notice, "never \"wasn't snoozed\" without the Node saying so")

        // The Node now applies the first schedule. A retry at another time reuses its job.
        try await scheduling.applyHeldSchedules()
        let retried = await subject.snooze(plans(), until: now.addingTimeInterval(7_200))
        XCTAssertTrue(retried)
        let stored = await fake.stored
        XCTAssertEqual(Array(stored.keys), ["sjob-1"], "one snooze")
        XCTAssertEqual(stored["sjob-1"]?.job.dueAt, now.addingTimeInterval(7_200))
        await subject.reload()
        XCTAssertEqual(subject.rows.map(\.jobID), ["sjob-1"])
        XCTAssertEqual(subject.rows.map(\.isConfirmed), [true])
        XCTAssertEqual(subject.notice?.undo, .unsnooze([ReminderJob(jobID: "sjob-1", accountID: node)]))
    }

    func testAFallbackDuringTheScheduleIsStillHeldAsMaybeSnoozedWithItsJobID() async throws {
        let fake = FakeNodeSchedulingClient()
        let scheduling = ScriptedScheduling(fake)
        let subject = model(scheduling)
        let flip = AvailabilityFlip { [unowned self] in self.availability[self.node] = .unavailable(reason: "Your own server isn't reachable") }
        await scheduling.refuseTheNextScheduleAsFallback(after: flip)
        let snoozed = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        XCTAssertFalse(snoozed)
        // The client's own refusal and a lost answer both arrive as "unreachable": it may have gone out.
        XCTAssertEqual(subject.errorMessage,
                       "Your own server didn't answer. This conversation may already have a reminder. If it's not in your Inbox, it comes back at \(time(now.addingTimeInterval(3_600))).")
        XCTAssertEqual(subject.rows.map(\.isConfirmed), [false], "held as maybe snoozed")

        availability[node] = .available
        let again = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        XCTAssertTrue(again)
        let stored = await fake.stored
        XCTAssertEqual(Array(stored.keys), ["sjob-1"], "the job ID stayed reserved")
    }

    func testSnoozingASnoozedConversationMovesItsTime() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        let moved = await subject.snooze(plans(), until: now.addingTimeInterval(7_200))
        XCTAssertTrue(moved)
        var stored = await scheduling.stored
        XCTAssertEqual(Array(stored.keys), ["sjob-1"])
        XCTAssertEqual(stored["sjob-1"]?.job.dueAt, now.addingTimeInterval(7_200))
        XCTAssertEqual(subject.notice?.title, "Reminder set for \(time(now.addingTimeInterval(7_200)))")
        XCTAssertEqual(subject.notice?.undo, .unsnooze([ReminderJob(
            jobID: "sjob-1", accountID: node, previous: PreviousReminderTime(dueAt: now.addingTimeInterval(3_600), payload: nil))]))

        // Once it came back, snoozing it again is a new snooze, even with the old row still shown.
        await scheduling.setState("sjob-1", "done")
        let again = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        XCTAssertTrue(again)
        stored = await scheduling.stored
        XCTAssertEqual(Set(stored.keys), ["sjob-1", "sjob-2"])
        XCTAssertEqual(subject.rows.map(\.jobID), ["sjob-2"])

        // A spent job ID still reserved (its answer was lost, and it finished before any
        // listing) is replaced, not refused.
        await scheduling.loseTheNextScheduleAnswer()
        _ = await subject.snooze(plans("m5"), until: now.addingTimeInterval(3_600))
        await scheduling.setState("sjob-3", "done")
        let replaced = await subject.snooze(plans("m5"), until: now.addingTimeInterval(7_200))
        XCTAssertTrue(replaced)
        stored = await scheduling.stored
        XCTAssertEqual(Set(stored.keys), ["sjob-1", "sjob-2", "sjob-3", "sjob-4"])
        XCTAssertEqual(stored["sjob-4"]?.job.dueAt, now.addingTimeInterval(7_200))
        XCTAssertNil(subject.errorMessage)
    }

    func testALostSnoozeAnswerIsConfirmedByAListingAndRetriesReuseTheJobID() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.loseTheNextScheduleAnswer()
        let subject = model(scheduling)
        let first = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        XCTAssertFalse(first)
        XCTAssertEqual(subject.rows.map(\.isConfirmed), [false])

        // Snoozing it again, at another time, reuses the job and moves it: never a second snooze.
        let retried = await subject.snooze(plans(), until: now.addingTimeInterval(7_200))
        XCTAssertTrue(retried)
        let stored = await scheduling.stored
        XCTAssertEqual(Array(stored.keys), ["sjob-1"])
        XCTAssertEqual(stored["sjob-1"]?.job.dueAt, now.addingTimeInterval(7_200))
        XCTAssertEqual(subject.notice?.undo, .unsnooze([ReminderJob(jobID: "sjob-1", accountID: node)]))
        XCTAssertEqual(subject.rows.map(\.jobID), ["sjob-1"])
        XCTAssertEqual(subject.rows.map(\.isConfirmed), [true])

        // A lost answer that a listing then finds is simply snoozed, without a notice.
        await scheduling.loseTheNextScheduleAnswer()
        _ = await subject.snooze(plans("m3"), until: now.addingTimeInterval(3_600))
        subject.dismissNotice()
        await subject.reload()
        XCTAssertEqual(subject.rows.map(\.jobID), ["sjob-2", "sjob-1"])
        XCTAssertEqual(subject.rows.map(\.isConfirmed), [true, true])
        XCTAssertNil(subject.notice)
    }

    func testAMaybeSnoozedRowOffersNoActions() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.setUnreachable(true)
        let subject = model(scheduling)
        _ = await subject.snooze(plans(), until: now.addingTimeInterval(60))
        await scheduling.setUnreachable(false)
        let held = try XCTUnwrap(subject.rows.first)
        let before = await scheduling.calls
        await subject.unsnooze(held)
        XCTAssertEqual(subject.notice?.title,
                       "Your own server hasn't confirmed this reminder yet. If it's not in your Inbox, it comes back at \(time(now.addingTimeInterval(60))).")
        await subject.changeTime(held, to: now.addingTimeInterval(600))
        let after = await scheduling.calls
        XCTAssertEqual(after, before)
    }

    func testUnsnoozeIsIdempotentAndSaysWhatBecameOfTheSnooze() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        for id in ["m1", "m2", "m3", "m4"] { _ = await subject.snooze(plans(id), until: now.addingTimeInterval(3_600)) }
        let rows = Dictionary(uniqueKeysWithValues: subject.rows.map { ($0.messageID.rawValue, $0) })
        await scheduling.setState("sjob-1", "cancelled")
        await scheduling.setState("sjob-2", "done")
        await scheduling.setState("sjob-3", "running")
        await scheduling.setState("sjob-4", "failed", lastError: "lease expired after the last attempt")

        subject.dismissNotice()
        await subject.unsnooze(try XCTUnwrap(rows["m1"]))
        XCTAssertNil(subject.errorMessage, "a cancelled snooze is already back")
        await subject.unsnooze(try XCTUnwrap(rows["m2"]))
        XCTAssertNil(subject.errorMessage, "a finished snooze is already back")
        subject.dismissNotice()
        await subject.unsnooze(try XCTUnwrap(rows["m3"]))
        XCTAssertNil(subject.errorMessage)
        XCTAssertEqual(subject.notice?.title, "This conversation is already coming back to your Inbox.")
        await subject.unsnooze(try XCTUnwrap(rows["m4"]))
        XCTAssertEqual(subject.errorMessage, "A reminder didn't finish. Plainpost is putting the conversation back in your Inbox.",
                       "a failed job says why, never its raw reason")
        let calls = await scheduling.calls
        XCTAssertFalse(calls.contains { $0.hasPrefix("update") || $0.hasPrefix("cancel") }, "nothing to change on finished jobs")

        // Unsnoozing twice (the first answer lost) is still one return.
        _ = await subject.snooze(plans("m5"), until: now.addingTimeInterval(3_600))
        let row = try XCTUnwrap(subject.rows.first { $0.messageID == MessageID("m5") })
        await subject.unsnooze(row)
        await subject.unsnooze(row)
        XCTAssertNil(subject.errorMessage)
        let job = await scheduling.job("sjob-5")
        XCTAssertEqual(job?.state, "scheduled")
        XCTAssertEqual(job.flatMap { ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: $0.payload) }?.manual, true)
    }

    func testAFailedUndoShowsItsReasonInTheToast() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        let toast = try XCTUnwrap(subject.notice)
        await scheduling.setUnreachable(true)
        await subject.undo(toast)
        XCTAssertEqual(subject.notice?.title, "Couldn't undo. Your own server isn't reachable. Remove it in Reminders.")
        XCTAssertNil(subject.notice?.undo)

        await scheduling.setUnreachable(false)
        await scheduling.setState("sjob-1", "failed", lastError: "Couldn't set a reminder: your mail provider wouldn't create the Plainpost/Snoozed folder.")
        await subject.undo(toast)
        XCTAssertEqual(subject.notice?.title, "Couldn't set a reminder: your mail provider wouldn't create the Plainpost/Snoozed folder.")
        await subject.reload()
        XCTAssertEqual(subject.notice?.title, "Couldn't set a reminder: your mail provider wouldn't create the Plainpost/Snoozed folder.",
                       "the Undo's answer was its report: not announced again")

        _ = await subject.snooze(plans("m3"), until: now.addingTimeInterval(3_600))
        let running = try XCTUnwrap(subject.notice)
        await scheduling.setState("sjob-2", "running")
        await subject.undo(running)
        XCTAssertEqual(subject.notice?.title, "This conversation is already coming back to your Inbox.")
        XCTAssertNil(subject.errorMessage)
    }

    func testChangeTimeOnceTheReturnHasBegunSaysItIsComingBack() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        let row = try XCTUnwrap(subject.rows.first)
        await scheduling.setState("sjob-1", "running")
        await subject.changeTime(row, to: now.addingTimeInterval(7_200))
        XCTAssertEqual(subject.errorMessage, "This conversation is already coming back to your Inbox.")
        await scheduling.setState("sjob-1", "done")
        await subject.changeTime(row, to: now.addingTimeInterval(7_200))
        XCTAssertEqual(subject.errorMessage, "This conversation has no reminder.")
    }

    func testANodeFailureReasonIsShownOnceVerbatim() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        await scheduling.setState("sjob-1", "failed", lastError: "Couldn't set a reminder: your mail provider wouldn't create the Plainpost/Snoozed folder.")
        subject.dismissNotice()
        await subject.reload()
        XCTAssertEqual(subject.notice?.title, "Couldn't set a reminder: your mail provider wouldn't create the Plainpost/Snoozed folder.")
        XCTAssertTrue(subject.rows.isEmpty)
        subject.dismissNotice()
        await subject.reload()
        XCTAssertNil(subject.notice, "shown once")
    }

    func testAPlatformFailureIsNeverShownRaw() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        await scheduling.setState("sjob-1", "failed", lastError: "lease expired after the last attempt")
        subject.dismissNotice()
        await subject.reload()
        XCTAssertEqual(subject.notice?.title, "A reminder didn't finish. Plainpost is putting the conversation back in your Inbox.")
    }

    func testAFailureShownOnceStaysSilentAfterARelaunch() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let seen = InMemorySnoozeFailureSeenStore()
        let subject = model(scheduling, seen: seen)
        _ = await subject.snooze(plans(), until: now.addingTimeInterval(7 * 86_400))
        await scheduling.setState("sjob-1", "failed", lastError: "Couldn't set a reminder: your server doesn't sync extra folders for this account.")
        subject.dismissNotice()
        await subject.reload()
        XCTAssertEqual(subject.notice?.title, "Couldn't set a reminder: your server doesn't sync extra folders for this account.")

        let relaunched = model(scheduling, seen: seen)
        await relaunched.reload()
        XCTAssertNil(relaunched.notice, "a future due time doesn't bring it back")
        XCTAssertEqual(seen.seenFailures(for: node), ["sjob-1"])
    }

    func testTheFirstListingOnADeviceShowsNoOldFailuresAndSeenIsPruned() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let payload = try ScheduledMailPayloadCodec.encode(SnoozePayload(messageID: "m9", subject: "", sender: "", manual: false))
        try await scheduling.schedule(jobID: "old", kind: .snoozeReturn, dueAt: now.addingTimeInterval(86_400), payload: payload, accountID: node)
        await scheduling.setState("old", "failed", lastError: "This conversation is too long for a reminder.")
        let seen = InMemorySnoozeFailureSeenStore()
        let subject = model(scheduling, seen: seen)
        await subject.reload()
        XCTAssertNil(subject.notice, "failed before this device ever listed the account")
        XCTAssertEqual(seen.seenFailures(for: node), ["old"])

        await scheduling.remove("old")
        await subject.reload()
        XCTAssertEqual(seen.seenFailures(for: node), [], "only what the latest listing shows is kept")
    }

    func testSeveralNewFailuresReadAsOneLine() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        for id in ["m1", "m2", "m3"] { _ = await subject.snooze(plans(id), until: now.addingTimeInterval(3_600)) }
        await scheduling.setState("sjob-1", "failed", lastError: "Couldn't set a reminder: your mail provider wouldn't create the Plainpost/Snoozed folder.")
        await scheduling.setState("sjob-2", "failed", lastError: "Couldn't set a reminder: your mail provider wouldn't create the Plainpost/Snoozed folder.")
        subject.dismissNotice()
        await subject.reload()
        XCTAssertEqual(subject.notice?.title, "Couldn't set a reminder: your mail provider wouldn't create the Plainpost/Snoozed folder.",
                       "the same reason is said once")

        _ = await subject.snooze(plans("m4"), until: now.addingTimeInterval(3_600))
        await scheduling.setState("sjob-3", "failed", lastError: "lease expired after the last attempt")
        await scheduling.setState("sjob-4", "failed", lastError: "This conversation is too long for a reminder.")
        subject.dismissNotice() // the "Reminder set for" toast
        XCTAssertEqual(subject.notice?.title, "Couldn't set a reminder: your mail provider wouldn't create the Plainpost/Snoozed folder.",
                       "the failure that toast covered comes back")
        subject.dismissNotice()
        await subject.reload()
        XCTAssertEqual(subject.notice?.title, "2 reminders didn't finish. Plainpost is putting their conversations back in your Inbox.")
    }

    func testChangeTimeRefusedOnAReturnThatIsRetryingSaysItIsComingBack() async throws {
        let fake = FakeNodeSchedulingClient()
        let scheduling = ScriptedScheduling(fake)
        let subject = model(scheduling)
        // Due, and still scheduled: the Node is retrying its return, and refuses a new time.
        let payload = try ScheduledMailPayloadCodec.encode(SnoozePayload(messageID: "m2", subject: "Plans", sender: "Ada", manual: false))
        try await fake.schedule(jobID: "due", kind: .snoozeReturn, dueAt: now.addingTimeInterval(-60), payload: payload, accountID: node)
        await scheduling.refuseUpdates(of: "due")
        await subject.reload()
        await subject.changeTime(try XCTUnwrap(subject.rows.first), to: now.addingTimeInterval(3_600))
        XCTAssertEqual(subject.errorMessage, "This conversation is already coming back to your Inbox.")
    }

    func testOnlyADefiniteHideDropsAMaybeSnoozedRow() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let gate = DefiniteHideGate()
        let subject = model(scheduling, gate: gate)
        gate.answer = .available
        await scheduling.setUnreachable(true)
        _ = await subject.snooze(plans(), until: now.addingTimeInterval(60))
        await scheduling.setUnreachable(false)
        XCTAssertEqual(subject.rows.count, 1)

        gate.answer = .hidden // the Node's feature list can't be read right now
        await subject.reload()
        XCTAssertEqual(subject.rows.map(\.isConfirmed), [false], "an unread gate keeps it")

        gate.definitelyHidden = true
        await subject.reload()
        XCTAssertTrue(subject.rows.isEmpty)
    }

    func testAListingThatFailsWhileAdoptingKeepsTheSnoozeHeld() async throws {
        let fake = FakeNodeSchedulingClient()
        let scheduling = ScriptedScheduling(fake)
        await fake.loseTheNextScheduleAnswer()
        let subject = model(scheduling)
        _ = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))

        // Snoozed again at another time: the Node refuses the reused job ID, and the listing that
        // would say at what time it holds it fails.
        await scheduling.failTheNextListing()
        let retried = await subject.snooze(plans(), until: now.addingTimeInterval(7_200))
        XCTAssertFalse(retried)
        XCTAssertEqual(subject.errorMessage,
                       "Your own server didn't answer. This conversation may already have a reminder. If it's not in your Inbox, it comes back at \(time(now.addingTimeInterval(3_600))).")
        XCTAssertEqual(subject.rows.map(\.jobID), ["sjob-1"])
        XCTAssertEqual(subject.rows.map(\.isConfirmed), [false], "no answer, so still held")

        // The job ID is still reserved: the next try moves that snooze, never a second one.
        let again = await subject.snooze(plans(), until: now.addingTimeInterval(7_200))
        XCTAssertTrue(again)
        let stored = await fake.stored
        XCTAssertEqual(Array(stored.keys), ["sjob-1"])
        XCTAssertEqual(stored["sjob-1"]?.job.dueAt, now.addingTimeInterval(7_200))
    }

    func testACancelledReloadDoesNotStopAnEarlierOneFromShowingItsRows() async throws {
        let fake = FakeNodeSchedulingClient()
        let payload = try ScheduledMailPayloadCodec.encode(SnoozePayload(messageID: "m2", subject: "Plans", sender: "Ada", manual: false))
        try await fake.schedule(jobID: "listed", kind: .snoozeReturn, dueAt: now.addingTimeInterval(3_600), payload: payload, accountID: node)
        let scheduling = ScriptedScheduling(fake)
        let subject = model(scheduling)
        await scheduling.holdListings()
        let first = Task { await subject.reload() }
        while await scheduling.heldListingCount < 1 { await Task.yield() }
        let second = Task { await subject.reload() }
        while await scheduling.heldListingCount < 2 { await Task.yield() }
        second.cancel()
        await scheduling.releaseListings()
        await second.value
        await first.value
        XCTAssertEqual(subject.rows.map(\.jobID), ["listed"], "the cancelled reload wrote nothing and blocked nothing")
    }

    func testTheSnoozeToastDoesNotHideAFailureTheSameListingFound() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.snooze(plans("m1"), until: now.addingTimeInterval(3_600))
        await scheduling.setState("sjob-1", "failed", lastError: "Couldn't set a reminder: your mail provider wouldn't create the Plainpost/Snoozed folder.")
        subject.dismissNotice()

        _ = await subject.snooze(plans("m2"), until: now.addingTimeInterval(3_600))
        XCTAssertEqual(subject.notice?.title, "Reminder set for \(time(now.addingTimeInterval(3_600)))", "this snooze's toast, with its Undo")
        XCTAssertEqual(subject.notice?.undo, .unsnooze([ReminderJob(jobID: "sjob-2", accountID: node)]))
        subject.dismissNotice()
        XCTAssertEqual(subject.notice?.title, "Couldn't set a reminder: your mail provider wouldn't create the Plainpost/Snoozed folder.",
                       "the failure the same listing found shows next")
        subject.dismissNotice()
        XCTAssertNil(subject.notice)
    }

    func testANewFailureDoesNotHideThatAHeldSnoozeWasntSnoozed() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.snooze(plans("m3"), until: now.addingTimeInterval(3_600))
        await scheduling.setUnreachable(true)
        _ = await subject.snooze(plans("m2"), until: now.addingTimeInterval(3_600))
        await scheduling.setUnreachable(false)
        await scheduling.setState("sjob-1", "failed", lastError: "This conversation is too long for a reminder.")
        await scheduling.refuseSchedules(of: .snoozeReturn)
        subject.dismissNotice()

        await subject.reload()
        XCTAssertEqual(subject.notice?.title, "A reminder wasn't set. The conversation is still in your Inbox.")
        subject.dismissNotice()
        XCTAssertEqual(subject.notice?.title, "This conversation is too long for a reminder.")
    }

    func testAResendSkipsASnoozeThatChangedWhileTheListingWasSettling() async throws {
        let fake = FakeNodeSchedulingClient()
        let scheduling = ScriptedScheduling(fake)
        let subject = model(scheduling)
        let targets = ["sjob-1": plans("m2"), "sjob-2": plans("m3")]
        await fake.setUnreachable(true)
        _ = await subject.snooze(plans("m2"), until: now.addingTimeInterval(3_600))
        _ = await subject.snooze(plans("m3"), until: now.addingTimeInterval(3_600))
        await fake.setUnreachable(false)

        // While the first held snooze is sent again, the other one is snoozed for later and its
        // answer is lost: it must not be sent again at its old time.
        var changed: String?
        let hook = ScheduleHook { [unowned self] jobID in
            let other = jobID == "sjob-1" ? "sjob-2" : "sjob-1"
            changed = other
            await scheduling.holdTheNextScheduleAnswer()
            _ = await subject.snooze(try! XCTUnwrap(targets[other]), until: self.now.addingTimeInterval(7_200))
        }
        await scheduling.runBeforeTheNextSchedule(hook)
        await subject.reload()

        let other = try XCTUnwrap(changed)
        let resent = await fake.job(other)
        XCTAssertNil(resent, "never sent again at the time it had before")
        let row = try XCTUnwrap(subject.rows.first { $0.jobID == other })
        XCTAssertEqual(row.wakeAt, now.addingTimeInterval(7_200))
        XCTAssertFalse(row.isConfirmed)
    }

    // MARK: Modes and batches

    private func newest(_ id: String, subject: String = "Plans") -> SnoozeTarget {
        SnoozeTarget(messageID: MessageID(id), accountID: node, subject: subject, sender: "Ada")
    }

    func testRemindSendsModeInPayload() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        let result = await subject.remind([plans()], until: now.addingTimeInterval(3_600), mode: .ifNoReply)
        XCTAssertEqual(result, ReminderBatchResult(accepted: [plans()], refused: [], wakeAt: now.addingTimeInterval(3_600)))
        let job = await scheduling.job("sjob-1")
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: try XCTUnwrap(job).payload)?.mode, .ifNoReply)
    }

    func testRemindingAgainWithAnotherModeChangesTheJobsMode() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.remind([plans()], until: now.addingTimeInterval(3_600), mode: .ifNoReply)
        _ = await subject.remind([plans()], until: now.addingTimeInterval(7_200), mode: .regardless)
        XCTAssertEqual(subject.rows.map(\.jobID), ["sjob-1"])
        XCTAssertEqual(subject.rows.first?.mode, .regardless)
        XCTAssertEqual(subject.rows.first?.wakeAt, now.addingTimeInterval(7_200))
    }

    func testChangeTimeKeepsTheMode() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.remind([plans()], until: now.addingTimeInterval(3_600), mode: .regardless)
        await subject.changeTime(try XCTUnwrap(subject.rows.first), to: now.addingTimeInterval(7_200))
        XCTAssertEqual(subject.rows.first?.mode, .regardless)
    }

    private func threaded(_ id: String) -> SnoozeTarget {
        SnoozeTarget(messageID: MessageID(id), accountID: node, subject: "Plans", sender: "Ada", conversationKey: "thread")
    }

    func testTwoMessagesOfAConversationAreOneJob() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        let result = await subject.remind([threaded("a"), threaded("b")], until: now.addingTimeInterval(3_600), mode: .standard)
        XCTAssertEqual(result.accepted.map(\.messageID.rawValue), ["a"])
        let stored = await scheduling.stored
        XCTAssertEqual(Set(stored.keys), ["sjob-1"])
        XCTAssertTrue(subject.notice?.title.hasPrefix("Reminder set for ") == true, "a batch of one says so")
    }

    /// A Regardless reply is newer than the message reminded about: H on its row moves the reminder.
    func testRemindOnAReplyMovesTheConversationsReminder() async throws {
        let scheduling = FakeNodeSchedulingClient()
        var next = 0
        let subject = SnoozedMailModel(
            scheduling: scheduling, gate: PerAccountFeatureGate { _, _ in .available }, accounts: { [node] in [node] },
            target: { _, _ in nil }, now: { [now] in now }, makeID: { next += 1; return "sjob-\(next)" },
            calendar: Calendar(identifier: .gregorian), locale: Locale(identifier: "en_GB"),
            conversationKey: { _, _ in "thread" }
        )
        await subject.remind([threaded("older")], until: now.addingTimeInterval(3_600), mode: .regardless)
        await subject.reload()
        XCTAssertEqual(subject.rows.map(\.conversationKey), ["thread"], "a listed job knows its conversation")

        XCTAssertEqual(subject.liveReminder(for: threaded("reply"))?.jobID, "sjob-1")
        let later = now.addingTimeInterval(7_200)
        let result = await subject.remind([threaded("reply")], until: later, mode: .ifNoReply)
        XCTAssertEqual(result.accepted.count, 1)
        let stored = await scheduling.stored
        XCTAssertEqual(Set(stored.keys), ["sjob-1"], "no second job")
        let job = try XCTUnwrap(stored["sjob-1"]?.job)
        XCTAssertEqual(job.dueAt, later)
        let payload = ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: job.payload)
        XCTAssertEqual(payload?.messageID, "older", "it keeps naming its own message")
        XCTAssertEqual(payload?.mode, .ifNoReply)
    }

    private func relaunched(_ scheduling: FakeNodeSchedulingClient, storeKnows: @escaping (MessageID, AccountID) -> String?) -> SnoozedMailModel {
        var next = 100
        return SnoozedMailModel(
            scheduling: scheduling, gate: PerAccountFeatureGate { _, _ in .available }, accounts: { [node] in [node] },
            target: { _, _ in nil }, now: { [now] in now }, makeID: { next += 1; return "sjob-\(next)" },
            calendar: Calendar(identifier: .gregorian), locale: Locale(identifier: "en_GB"), conversationKey: storeKnows
        )
    }

    func testThePayloadKeepsTheConversationAcrossARelaunch() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await model(scheduling).remind([threaded("older")], until: now.addingTimeInterval(3_600), mode: .regardless)
        let stored = await scheduling.stored
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: try XCTUnwrap(stored["sjob-1"]).job.payload)?.conversationKey, "thread")

        // The reminded message is in the Node's folder, not in this store.
        let subject = relaunched(scheduling) { _, _ in nil }
        await subject.reload()
        XCTAssertEqual(subject.rows.map(\.conversationKey), ["thread"])
        await subject.remind([threaded("reply")], until: now.addingTimeInterval(7_200), mode: .regardless)
        let after = await scheduling.stored
        XCTAssertEqual(Set(after.keys), ["sjob-1"], "no second job after a relaunch")
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: try XCTUnwrap(after["sjob-1"]).job.payload)?.conversationKey, "thread")
    }

    func testARebuiltMirrorStillFindsTheReminder() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await model(scheduling).remind([threaded("older")], until: now.addingTimeInterval(3_600), mode: .standard)
        // A rebuilt mirror's own lookup says something else: the payload decides.
        let subject = relaunched(scheduling) { _, _ in "rebuilt-key" }
        await subject.reload()
        XCTAssertEqual(subject.liveReminder(for: threaded("reply"))?.jobID, "sjob-1")
        // The same message under a key of its own is still that reminder.
        let renamed = SnoozeTarget(messageID: MessageID("older"), accountID: node, subject: "Plans", sender: "Ada", conversationKey: "rebuilt-thread")
        XCTAssertEqual(subject.liveReminder(for: renamed)?.jobID, "sjob-1")
        await subject.remind([renamed], until: now.addingTimeInterval(7_200), mode: .standard)
        let after = await scheduling.stored
        XCTAssertEqual(Set(after.keys), ["sjob-1"])
    }

    func testAJobWithoutAKeyInItsPayloadAsksTheStore() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await model(scheduling).remind([newest("older")], until: now.addingTimeInterval(3_600), mode: .standard)
        let subject = relaunched(scheduling) { _, _ in "thread" }
        await subject.reload()
        XCTAssertEqual(subject.rows.map(\.conversationKey), ["thread"])
    }

    func testPartOfASelectionNotSyncedIsSaidAndTheRestGetThePicker() {
        let subject = SnoozedMailModel(
            scheduling: FakeNodeSchedulingClient(), gate: PerAccountFeatureGate { _, _ in .available }, accounts: { [node] in [node] },
            target: { id, account in id.rawValue == "unlinked" ? nil : SnoozeTarget(messageID: id, accountID: account, subject: "Plans", sender: "Ada") }
        )
        subject.requestRemind([(MessageID("a"), node), (MessageID("unlinked"), node)], unresolved: 1)
        XCTAssertEqual(subject.requestedTargets.map(\.messageID.rawValue), ["a"])
        XCTAssertEqual(subject.notice?.title, "2 of 3 conversations haven't synced yet, so they aren't included.")
        XCTAssertEqual(SnoozedMailModel.notSyncedLine(skipped: 1, total: 1), SnoozedMailModel.notSynced)
        XCTAssertEqual(SnoozedMailModel.notSyncedLine(skipped: 2, total: 2), "These conversations haven't synced yet. Try again in a moment.")
    }

    func testABatchThatMovesAReminderKeepsItsMode() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        await subject.remind([newest("a")], until: now.addingTimeInterval(3_600), mode: .regardless)
        await subject.remind([newest("a"), newest("b")], until: now.addingTimeInterval(7_200), mode: .standard)
        let stored = await scheduling.stored
        XCTAssertEqual(stored.count, 2)
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: stored["sjob-1"]!.job.payload)?.mode, .regardless)
        XCTAssertEqual(stored["sjob-1"]?.job.dueAt, now.addingTimeInterval(7_200))
        XCTAssertEqual(ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: stored["sjob-2"]!.job.payload)?.mode, .standard)
    }

    func testBatchSchedulesOneJobPerConversation() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        let targets = [newest("a"), newest("b"), newest("c"), newest("a")]
        let result = await subject.remind(targets, until: now.addingTimeInterval(3_600), mode: .standard)
        XCTAssertEqual(result.accepted.map(\.messageID.rawValue), ["a", "b", "c"], "a target named twice is one job")
        let stored = await scheduling.stored
        XCTAssertEqual(Set(stored.keys), ["sjob-1", "sjob-2", "sjob-3"])
        XCTAssertEqual(Set(stored.values.map(\.job.dueAt)), [now.addingTimeInterval(3_600)])
        XCTAssertEqual(subject.notice?.title, "3 reminders set", "one toast")
        subject.dismissNotice()
        XCTAssertNil(subject.notice)
    }

    func testBatchUndoCancelsOnlyAccepted() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        // The Node takes a, refuses b and takes c.
        await scheduling.refuseScheduling(ofJobs: ["sjob-2"])
        let result = await subject.remind([newest("a"), newest("b", subject: "Invoice"), newest("c")],
                                          until: now.addingTimeInterval(3_600), mode: .standard)
        XCTAssertEqual(result.accepted.map(\.messageID.rawValue), ["a", "c"])
        XCTAssertEqual(result.refused.map(\.target.messageID.rawValue), ["b"])
        let toast = try XCTUnwrap(subject.notice)
        XCTAssertTrue(toast.title.hasPrefix("2 reminders set."), toast.title)
        XCTAssertTrue(toast.title.contains("Invoice"), "the toast names what was refused: \(toast.title)")
        XCTAssertEqual(toast.undo, .unsnooze([ReminderJob(jobID: "sjob-1", accountID: node), ReminderJob(jobID: "sjob-3", accountID: node)]))

        await subject.undo(toast)
        let stored = await scheduling.stored
        XCTAssertEqual(Set(stored.keys), ["sjob-1", "sjob-3"], "nothing asked of the refused one")
        XCTAssertEqual(Set(stored.values.map(\.job.dueAt)), [now])
        let manual = stored.values.map { ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: $0.job.payload)?.manual }
        XCTAssertEqual(manual, [true, true])
        XCTAssertTrue(subject.rows.isEmpty)
    }

    func testAWhollyRefusedBatchHasNoUndo() async throws {
        let scheduling = FakeNodeSchedulingClient()
        await scheduling.refuseSchedules(of: .snoozeReturn)
        let subject = model(scheduling)
        let result = await subject.remind([newest("a", subject: "One"), newest("b", subject: "Two")],
                                          until: now.addingTimeInterval(3_600), mode: .standard)
        XCTAssertTrue(result.accepted.isEmpty)
        XCTAssertNil(subject.notice?.undo)
        XCTAssertEqual(subject.notice?.title, "“One”, “Two” weren't set: A reminder can't be set on this conversation now.")
        XCTAssertEqual(subject.errorMessage, subject.notice?.title)
    }

    func testABatchUndoThatPartlyFailsSaysHowMany() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.remind([newest("a"), newest("b")], until: now.addingTimeInterval(3_600), mode: .standard)
        let toast = try XCTUnwrap(subject.notice)
        await scheduling.removeJob("sjob-2")
        await subject.undo(toast)
        XCTAssertEqual(subject.notice?.title, "Couldn't undo 1 reminder. Remove it in Reminders.")
    }

    func testUndoingAMovedReminderPutsItsOldTimeBack() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.remind([plans()], until: now.addingTimeInterval(3_600), mode: .ifNoReply)
        _ = await subject.remind([plans()], until: now.addingTimeInterval(7_200), mode: .regardless)
        await subject.undo(try XCTUnwrap(subject.notice))
        let job = await scheduling.job("sjob-1")
        XCTAssertEqual(job?.dueAt, now.addingTimeInterval(3_600), "Undo of a new time isn't Remove Reminder")
        let payload = ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: try XCTUnwrap(job).payload)
        XCTAssertEqual(payload?.mode, .ifNoReply)
        XCTAssertEqual(payload?.manual, false)
        XCTAssertEqual(subject.rows.first?.wakeAt, now.addingTimeInterval(3_600))
    }

    func testTheNewestBatchIsUndoableUntilItsToastGoes() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.remind([newest("a")], until: now.addingTimeInterval(3_600), mode: .standard)
        _ = await subject.remind([newest("b")], until: now.addingTimeInterval(3_600), mode: .standard)
        XCTAssertEqual(subject.newestBatch?.setAt, now)
        await subject.undoNewestBatch()
        XCTAssertNil(subject.newestBatch)
        let first = await scheduling.job("sjob-1")
        let second = await scheduling.job("sjob-2")
        XCTAssertEqual(first?.dueAt, now.addingTimeInterval(3_600))
        XCTAssertEqual(second?.dueAt, now)

        _ = await subject.remind([newest("c")], until: now.addingTimeInterval(3_600), mode: .standard)
        XCTAssertNotNil(subject.newestBatch)
        subject.dismissNotice()
        XCTAssertNil(subject.newestBatch, "gone with its toast")
    }

    /// The newest batch is a host kind on the undo ledger (A6), exactly while its toast is up: Z takes it back, and a
    /// batch whose toast went leaves the stack.
    func testLedgerZUndoesTheNewestBatchWhileItsToastIsUp() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        let ledger = UndoLedger(transport: nil)
        ledger.now = { self.now }
        subject.undoLedger = ledger
        _ = await subject.remind([newest("a")], until: now.addingTimeInterval(3_600), mode: .standard)
        let entry = ledger.newestOpen()
        XCTAssertEqual(entry?.hostKind, .snooze)
        XCTAssertEqual(entry?.title, subject.newestBatch?.notice.title)
        XCTAssertEqual(ledger.entries.count, 1)

        XCTAssertTrue(ledger.undoNewest())
        for _ in 0..<200 where subject.newestBatch != nil { await Task.yield() }
        for _ in 0..<40 { await Task.yield() }
        XCTAssertNil(subject.newestBatch)
        let job = await scheduling.job("sjob-1")
        XCTAssertEqual(job?.dueAt, now, "back now")
        XCTAssertFalse(ledger.canUndo)

        _ = await subject.remind([newest("b")], until: now.addingTimeInterval(3_600), mode: .standard)
        XCTAssertTrue(ledger.canUndo)
        subject.dismissNotice()
        XCTAssertFalse(ledger.canUndo, "gone with its toast")
    }

    func testZCantUndoABatchWhoseToastWasReplaced() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.remind([newest("a")], until: now.addingTimeInterval(3_600), mode: .standard)
        _ = await subject.remind([newest("b")], until: now.addingTimeInterval(-60), mode: .standard)
        XCTAssertNil(subject.newestBatch, "its toast is gone")
        subject.dismissNotice()
        await subject.undoNewestBatch()
        let job = await scheduling.job("sjob-1")
        XCTAssertEqual(job?.dueAt, now.addingTimeInterval(3_600), "no-op")
    }

    func testReloadReadsMode() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.remind([plans()], until: now.addingTimeInterval(3_600), mode: .ifNoReply)
        let fresh = model(scheduling)
        await fresh.reload()
        XCTAssertEqual(fresh.rows.map(\.mode), [.ifNoReply])
    }

    func testLiveReminderForMessage() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        XCTAssertNil(subject.liveReminder(for: plans("m2")))
        _ = await subject.remind([plans()], until: now.addingTimeInterval(3_600), mode: .regardless)
        XCTAssertEqual(subject.liveReminder(for: plans("m2"))?.jobID, "sjob-1")
        XCTAssertNil(subject.liveReminder(for: plans("m3")))
        await subject.unsnooze(try XCTUnwrap(subject.rows.first))
        XCTAssertNil(subject.liveReminder(for: plans("m2")))

        await scheduling.setUnreachable(true)
        _ = await subject.remind([plans("m4")], until: now.addingTimeInterval(3_600), mode: .standard)
        XCTAssertNil(subject.liveReminder(for: plans("m4")), "the Node hasn't confirmed it")
    }

    func testToastSaysReminderSetFor() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.remind([plans()], until: now.addingTimeInterval(3_600), mode: .standard)
        XCTAssertEqual(subject.notice?.title, "Reminder set for \(time(now.addingTimeInterval(3_600)))")
    }

    func testAMessageTheNodeCantBeToldOfYetIsNeverSnoozed() async {
        let scheduling = FakeNodeSchedulingClient()
        availability = [node: .available]
        let subject = SnoozedMailModel(
            scheduling: scheduling,
            gate: PerAccountFeatureGate { [unowned self] _, account in self.availability[account] ?? .hidden },
            accounts: { [node] in [node] }, target: { _, _ in nil }
        )
        subject.requestRemind([(id: MessageID("m2"), accountID: node)])
        XCTAssertEqual(subject.requestedTargets, [], "no time sheet")
        XCTAssertNotNil(subject.notice, "it says why")
        let calls = await scheduling.calls
        XCTAssertEqual(calls, [], "nothing is sent")
    }

    func testTheSameSnoozeTwiceWhileTheFirstIsOnItsWaySaysSo() async throws {
        let fake = FakeNodeSchedulingClient()
        let scheduling = ScriptedScheduling(fake)
        let subject = model(scheduling)
        var second: Bool?
        await scheduling.runBeforeTheNextSchedule(ScheduleHook { [unowned self] _ in
            second = await subject.snooze(self.plans(), until: self.now.addingTimeInterval(7_200))
            XCTAssertEqual(subject.notice?.title, "Already setting a reminder on this conversation…")
        })
        let first = await subject.snooze(plans(), until: now.addingTimeInterval(3_600))
        XCTAssertTrue(first)
        XCTAssertEqual(second, false)
        let stored = await fake.stored
        XCTAssertEqual(Array(stored.keys), ["sjob-1"])
    }

    func testAnActionsToastQueuesAgainTheFailureItCovers() async throws {
        let scheduling = FakeNodeSchedulingClient()
        let subject = model(scheduling)
        _ = await subject.snooze(plans("m1"), until: now.addingTimeInterval(3_600))
        await scheduling.setState("sjob-1", "failed", lastError: "This conversation is too long for a reminder.")
        subject.dismissNotice()
        await subject.reload()
        XCTAssertEqual(subject.notice?.title, "This conversation is too long for a reminder.")

        // A snooze the user makes now covers it; the failure shows again after.
        _ = await subject.snooze(plans("m2"), until: now.addingTimeInterval(3_600))
        XCTAssertEqual(subject.notice?.undo, .unsnooze([ReminderJob(jobID: "sjob-2", accountID: node)]))
        subject.dismissNotice()
        XCTAssertEqual(subject.notice?.title, "This conversation is too long for a reminder.")
        subject.dismissNotice()
        XCTAssertNil(subject.notice)
    }

    func testAListingStartedBeforeASnoozeNeverHidesItsRow() async throws {
        let fake = FakeNodeSchedulingClient()
        let scheduling = ScriptedScheduling(fake)
        let subject = model(scheduling)
        await scheduling.holdListings()
        // Reads the Node before the snooze exists, and is answered only after it is listed here.
        let stale = Task { await subject.reload() }
        while await scheduling.heldListingCount < 1 { await Task.yield() }
        let snoozing = Task { await subject.snooze(plans(), until: now.addingTimeInterval(3_600)) }
        while await scheduling.heldListingCount < 2 { await Task.yield() }
        XCTAssertEqual(subject.rows.map(\.jobID), ["sjob-1"], "listed as soon as the Node took it")

        await scheduling.releaseFirstListing()
        await stale.value
        XCTAssertEqual(subject.rows.map(\.jobID), ["sjob-1"], "the older listing doesn't take it away")
        await scheduling.releaseListings()
        let snoozed = await snoozing.value
        XCTAssertTrue(snoozed)
        XCTAssertEqual(subject.rows.map(\.jobID), ["sjob-1"])
    }

    func testTheSeenFailuresStoreKeepsEachAccountsSetInItsDefaults() throws {
        let suite = UUID().uuidString
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let store = UserDefaultsSnoozeFailureSeenStore(defaults: defaults)
        XCTAssertNil(store.seenFailures(for: node), "never listed on this device")
        store.setSeenFailures(["b", "a"], for: node)
        store.setSeenFailures([], for: direct)
        let relaunched = UserDefaultsSnoozeFailureSeenStore(defaults: defaults)
        XCTAssertEqual(relaunched.seenFailures(for: node), ["a", "b"])
        XCTAssertEqual(relaunched.seenFailures(for: direct), [], "listed, with nothing failed")
        XCTAssertEqual(defaults.dictionary(forKey: "plainpost.snooze.seenFailures")?[node.rawValue] as? [String], ["a", "b"])
    }

    func testDeletingAMailAccountForgetsOnlyItsSeenFailures() async throws {
        let suite = UUID().uuidString
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let store = UserDefaultsSnoozeFailureSeenStore(defaults: defaults)
        store.setSeenFailures(["a"], for: node)
        store.setSeenFailures(["b"], for: direct)

        let delete = PlainpostAppRuntime.forgettingSnoozeFailures(after: { _ in }, defaults: defaults)
        try await delete(node)

        XCTAssertNil(store.seenFailures(for: node))
        XCTAssertEqual(store.seenFailures(for: direct), ["b"])
    }

    func testAFailedMailAccountDeletionKeepsItsSeenFailures() async throws {
        let suite = UUID().uuidString
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let store = UserDefaultsSnoozeFailureSeenStore(defaults: defaults)
        store.setSeenFailures(["a"], for: node)

        let delete = PlainpostAppRuntime.forgettingSnoozeFailures(after: { _ in throw CocoaError(.fileWriteUnknown) }, defaults: defaults)
        do { try await delete(node); XCTFail("the deletion failed") } catch {}

        XCTAssertEqual(store.seenFailures(for: node), ["a"])
    }
}

/// Runs on the main actor before the scripted client answers a schedule, like another action
/// the user takes while it is on its way.
@MainActor
private final class ScheduleHook {
    private let run: (String) async -> Void
    init(_ run: @escaping (String) async -> Void) { self.run = run }
    func fire(_ jobID: String) async { await run(jobID) }
}

/// A gate whose `.hidden` is definite only when the test says so.
@MainActor
private final class DefiniteHideGate: SyncNodeFeatureGating {
    var answer: SyncNodeFeatureAvailability = .hidden
    var definitelyHidden = false

    func availability(of feature: SyncNodeFeature, for accountID: AccountID) -> SyncNodeFeatureAvailability {
        accountID == AccountID("acc_node") ? answer : .hidden
    }

    func isDefinitelyHidden(_ feature: SyncNodeFeature, for accountID: AccountID) -> Bool {
        accountID == AccountID("acc_node") ? definitelyHidden : true
    }
}

/// Runs on the main actor while the scripted client is answering, like a gate that changes
/// mid-request.
@MainActor
private final class AvailabilityFlip {
    private let run: () -> Void
    init(_ run: @escaping () -> Void) { self.run = run }
    func fire() { run() }
}

/// Wraps the fake Node with answers it can't script: a schedule the Node holds as pending
/// (no answer, applied later), one the client refuses because the account just went to
/// fallback, and updates refused for one job.
private actor ScriptedScheduling: ScheduledMailClient {
    private let inner: FakeNodeSchedulingClient
    private var holdNext = false
    private var heldSchedules: [String: (content: ScheduledMailContent, dueAt: Date, accountID: AccountID)] = [:]
    private var fallbackNext: AvailabilityFlip?
    private var refusedUpdates: Set<String> = []
    private var failNextListing = false
    private var listingsHeld = false
    private var heldListings: [CheckedContinuation<Void, Never>] = []
    private var beforeNextSchedule: ScheduleHook?

    init(_ inner: FakeNodeSchedulingClient) { self.inner = inner }

    func failTheNextListing() { failNextListing = true }
    func runBeforeTheNextSchedule(_ hook: ScheduleHook) { beforeNextSchedule = hook }

    /// Listings read the Node at once, then wait for their answer until released; a listing
    /// whose task was cancelled meanwhile then throws, as the brokered client does.
    func holdListings() { listingsHeld = true }
    var heldListingCount: Int { heldListings.count }
    func releaseListings() {
        listingsHeld = false
        let held = heldListings
        heldListings = []
        for listing in held { listing.resume() }
    }
    /// Answers the oldest held listing only.
    func releaseFirstListing() {
        guard !heldListings.isEmpty else { return }
        heldListings.removeFirst().resume()
    }

    func holdTheNextScheduleAnswer() { holdNext = true }
    func refuseTheNextScheduleAsFallback(after flip: AvailabilityFlip) { fallbackNext = flip }
    func refuseUpdates(of jobID: String) { refusedUpdates.insert(jobID) }

    /// The Node applies what it held.
    func applyHeldSchedules() async throws {
        let held = heldSchedules
        heldSchedules = [:]
        for (jobID, op) in held {
            try await inner.schedule(jobID: jobID, content: op.content, dueAt: op.dueAt, accountID: op.accountID)
        }
    }

    func schedule(jobID: String, content: ScheduledMailContent, dueAt: Date, accountID: AccountID) async throws {
        if let hook = beforeNextSchedule {
            beforeNextSchedule = nil
            await hook.fire(jobID)
        }
        if let flip = fallbackNext {
            fallbackNext = nil
            await flip.fire()
            throw ScheduledMailError.nodeUnreachable // refused before anything was sent
        }
        if holdNext {
            holdNext = false
            heldSchedules[jobID] = (content, dueAt, accountID)
            throw ScheduledMailError.nodeUnreachable // pending: no answer yet
        }
        if let held = heldSchedules[jobID], held.dueAt == dueAt, held.content == content {
            throw ScheduledMailError.nodeUnreachable // the same request, still pending
        }
        try await inner.schedule(jobID: jobID, content: content, dueAt: dueAt, accountID: accountID)
    }

    func update(jobID: String, kind: NodeScheduledJobKind, dueAt: Date?, content: ScheduledMailContent?, accountID: AccountID) async throws {
        guard !refusedUpdates.contains(jobID) else { throw ScheduledMailError.rejected }
        try await inner.update(jobID: jobID, kind: kind, dueAt: dueAt, content: content, accountID: accountID)
    }

    func cancel(jobID: String, kind: NodeScheduledJobKind, accountID: AccountID) async throws {
        try await inner.cancel(jobID: jobID, kind: kind, accountID: accountID)
    }

    func jobs(kind: NodeScheduledJobKind, accountID: AccountID) async throws -> [ScheduledMailJob] {
        if failNextListing {
            failNextListing = false
            throw ScheduledMailError.nodeUnreachable
        }
        let read = try await inner.jobs(kind: kind, accountID: accountID)
        if listingsHeld {
            await withCheckedContinuation { heldListings.append($0) }
            try Task.checkCancellation()
        }
        return read
    }
}

extension SnoozedMailModel {
    /// One conversation, in the standard mode: whether the Node took it.
    @discardableResult
    func snooze(_ target: SnoozeTarget, until date: Date) async -> Bool {
        await remind([target], until: date, mode: .standard).accepted == [target]
    }
}

@MainActor
final class ReturnedReminderRowTests: XCTestCase {
    private func message(_ id: String, thread: String?, sentAt: TimeInterval, returnedAt: Date? = nil) -> MailboxListMessage {
        MailboxListMessage(
            id: MessageID(id), threadID: thread.map { ThreadID($0) }, from: EmailAddress("a@x.test"), subject: "S", preview: "",
            smartCategory: .personal, sentAt: Date(timeIntervalSince1970: sentAt), returnedReminderAt: returnedAt
        )
    }

    func testTheThreadedListKeepsReturnedRemindersOnTopWithTheirFlag() {
        let returned = Date(timeIntervalSince1970: 500)
        let rows = MessageRowModel.threadedRows(pinningReturnedReminders: true, from: [
            message("new", thread: "n", sentAt: 300),
            message("old", thread: "o", sentAt: 100, returnedAt: returned),
            message("older", thread: "x", sentAt: 50, returnedAt: returned.addingTimeInterval(10)),
        ])
        XCTAssertEqual(rows.map(\.id), ["older", "old", "new"])
        XCTAssertEqual(rows.map(\.isReturnedReminder), [true, true, false])
    }

    func testOnlyImportantPinsThem() {
        let rows = MessageRowModel.threadedRows(from: [
            message("new", thread: "n", sentAt: 300),
            message("old", thread: "o", sentAt: 100, returnedAt: Date(timeIntervalSince1970: 500)),
        ])
        XCTAssertEqual(rows.map(\.id), ["new", "old"], "All Inboxes, or Smart Inbox off: by date")
        XCTAssertEqual(rows.map(\.isReturnedReminder), [false, true], "with the chip")
    }

    #if os(macOS)
    func testTheMacRowShowsTheChipWhereverItIsListed() {
        let row = MailMessageListRow(
            row: MessageRowModel(message: message("m", thread: nil, sentAt: 1, returnedAt: Date())),
            selected: false, widthClass: .wide, mailActions: .preview(), performMessageAction: { _, _ in }
        )
        XCTAssertTrue(row.trailingMetadataPresentation.isReturnedReminder)
    }
    #endif

    func testTheFlagSurvivesARowsCopies() {
        let row = MessageRowModel(message: message("m", thread: nil, sentAt: 1, returnedAt: Date()))
        XCTAssertTrue(row.isReturnedReminder)
        XCTAssertTrue(row.replacing(isUnread: false).isReturnedReminder)
        XCTAssertTrue(row.replacing(isFlagged: true).isReturnedReminder)
        XCTAssertTrue(row.withWaitingForNode(true).isReturnedReminder)
    }
}

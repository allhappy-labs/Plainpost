import Foundation
import PlainpostCore
import PlainpostProtocolTypes
@testable import PlainpostService
import PlainpostTestSupport
import XCTest

/// The Mac service posts this Mac's Send Later and follow-up alerts (#95): it reads the core's jobs at start (the
/// launch cleanup), at the core's job events and after a scheduling request, takes a follow-up's alert back at a
/// reply, alerts a missed Send Later once, and hands a tap to the app that contains it.
@MainActor
final class ServiceDeviceJobAlertsTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_792_400_000)
    private let account = AccountID("acc_direct")

    private final class Jobs: @unchecked Sendable {
        var value = DeviceJobAlerts.none
        var reads = 0
    }

    private final class Through: @unchecked Sendable {
        var value: Date?
    }

    private func service(_ center: FakeDeviceJobAlertCenter, jobs: Jobs, through: Through = Through()) -> ServiceDeviceJobAlerts {
        ServiceDeviceJobAlerts(
            makePresenter: { [now] in
                DeviceJobAlertPresenter(center: center, soundEnabled: { false }, now: { now },
                                        missedAlertedThrough: { through.value }, setMissedAlertedThrough: { through.value = $0 },
                                        timeText: { _ in "Mon 09:00" }, platform: .mac)
            },
            read: { jobs.reads += 1; return jobs.value })
    }

    private func followUp(_ jobID: String) -> DeviceJobAlerts.FollowUp {
        .init(jobID: jobID, accountID: account, draftID: DraftID("drf-\(jobID)"), dueAt: now.addingTimeInterval(3_600),
              recipients: ["ada@example.test"], subject: "Plans")
    }

    private func due(_ jobID: String, end: CoreAPIV1.CoreJobDueEnd, notify: Bool) -> CoreAPIV1.CoreEvent {
        .jobDue(.init(jobID: jobID, jobKind: .directFollowUp, accountID: account.rawValue, dueAt: 0, endedAt: 0, end: end,
                      notify: notify, recorded: true, messageID: "", subject: "Plans", sender: ""))
    }

    private func envelope(_ kind: String) -> Data { Data(#"{"request":{"kind":"\#(kind)","accountID":"acc"}}"#.utf8) }

    /// Start (the service's launch) clears an alert whose job ended while nothing ran and sets the live one's; a
    /// scheduling request sets a new one's; a reply (`JobDue` without notify) takes it back at once.
    func testAFollowUpAlertIsAddedAndAReplyRemovesIt() async throws {
        let center = FakeDeviceJobAlertCenter()
        center.addPending(DeviceJobAlertPresenter.followUpID("fu-ended"))
        let jobs = Jobs()
        jobs.value = DeviceJobAlerts(followUps: [followUp("fu-1")], missedSends: [])
        let subject = service(center, jobs: jobs)
        await subject.start()
        XCTAssertNil(center.pending[DeviceJobAlertPresenter.followUpID("fu-ended")], "the launch cleanup")
        XCTAssertEqual(center.pending[DeviceJobAlertPresenter.followUpID("fu-1")]?.date, now.addingTimeInterval(3_600))

        // The app schedules another follow-up through the service's core: the answer is followed by a read.
        jobs.value = DeviceJobAlerts(followUps: [followUp("fu-1"), followUp("fu-2")], missedSends: [])
        await subject.requestAnswered(envelope("ScheduleMail"))?.value
        XCTAssertNotNil(center.pending[DeviceJobAlertPresenter.followUpID("fu-2")])
        // A request that changes no job reads nothing.
        let reads = jobs.reads
        XCTAssertNil(subject.requestAnswered(envelope("SaveDraft")))
        XCTAssertNil(subject.requestAnswered(Data("not json".utf8)))
        XCTAssertEqual(jobs.reads, reads)

        // A reply while the app is quit: the core's JobDue (reply, no notify) takes the alert back.
        jobs.value = DeviceJobAlerts(followUps: [followUp("fu-2")], missedSends: [])
        await subject.handle(due("fu-1", end: .reply, notify: false))
        XCTAssertNil(center.pending[DeviceJobAlertPresenter.followUpID("fu-1")])
        XCTAssertTrue(center.removed.contains([DeviceJobAlertPresenter.followUpID("fu-1")]))
        XCTAssertNotNil(center.pending[DeviceJobAlertPresenter.followUpID("fu-2")])
    }

    /// A Send Later missed while the app is quit alerts from the service at the core's `JobFailed`, once.
    func testAMissedSendLaterAlertsOnce() async throws {
        let center = FakeDeviceJobAlertCenter()
        let jobs = Jobs()
        let through = Through()
        let subject = service(center, jobs: jobs, through: through)
        await subject.start()
        XCTAssertTrue(center.added.isEmpty)
        let miss = DeviceJobAlerts.MissedSend(jobID: "send-1", accountID: account, draftID: DraftID("drf_kept"),
                                              dueAt: now.addingTimeInterval(-90_000), finishedAt: now, subject: "Invoice")
        jobs.value = DeviceJobAlerts(followUps: [], missedSends: [miss])
        let failed = CoreAPIV1.CoreEvent.jobFailed(.init(jobID: "send-1", jobKind: .directSendLater, accountID: account.rawValue,
                                                         failure: .missed))
        await subject.handle(failed)
        await subject.handle(failed)
        XCTAssertEqual(center.added.map(\.id), [DeviceJobAlertPresenter.missedSendID("send-1")])
        XCTAssertEqual(center.added.first?.tap, .missedSend(accountID: account, draftID: DraftID("drf_kept")))
        // The service restarts (a crash, a login): the miss isn't alerted again.
        await service(center, jobs: jobs, through: through).start()
        XCTAssertEqual(center.added.count, 1)
    }

    func testTheJobRequestsThatReadTheJobsAgain() {
        for kind in ["ScheduleMail", "UpdateScheduledMail", "CancelScheduledMail", "ScheduleJob", "CancelJob"] {
            XCTAssertTrue(ServiceDeviceJobAlerts.mayChangeJobs(envelope(kind)), kind)
        }
        XCTAssertFalse(ServiceDeviceJobAlerts.mayChangeJobs(envelope("Jobs")))
        var large = Data(#"{"request":{"kind":"ScheduleMail","pad":""#.utf8)
        large.append(Data(repeating: 0x61, count: ServiceDeviceJobAlerts.largestJobRequest))
        large.append(Data(#""}}"#.utf8))
        XCTAssertFalse(ServiceDeviceJobAlerts.mayChangeJobs(large), "a draft-sized envelope isn't parsed")
    }

    // MARK: The tap

    /// A tap on the service's alert opens its URL with the app the service is inside (launching it when quit).
    func testATapOpensTheAlertsURLWithTheContainingApp() throws {
        let opened = OpenedURLs()
        let service = URL(fileURLWithPath: "/Applications/Plainpost.app/Contents/Library/Helpers/PlainpostService.app")
        let handoff = ServiceAlertTapHandoff(serviceBundleURL: service) { url, app in opened.append(url, app) }
        XCTAssertEqual(handoff.appURL?.path, "/Applications/Plainpost.app")
        let tap = DeviceJobAlertTap.followUp(accountID: account, draftID: DraftID("drf_1"))
        handoff.open(try XCTUnwrap(DeviceJobAlertTap(userInfo: tap.userInfo as [AnyHashable: Any])))
        XCTAssertEqual(opened.calls.map(\.url), [tap.url])
        XCTAssertEqual(opened.calls.first?.app?.path, "/Applications/Plainpost.app")

        // A service outside an app (a development build): any app claiming the scheme.
        XCTAssertNil(ServiceAlertTapHandoff.containingApp(of: URL(fileURLWithPath: "/tmp/build/PlainpostService")))
        XCTAssertNil(ServiceAlertTapHandoff.containingApp(of: URL(fileURLWithPath: "/tmp/PlainpostService.app")))
        XCTAssertEqual(ServiceAlertTapHandoff(serviceBundleURL: URL(fileURLWithPath: "/tmp/x")).appBundleIdentifier,
                       "com.marynavdovenko.Plainpost")
    }

    /// The service reads the app's notification preferences, and the newest miss the app alerted until it has its own.
    func testTheServiceReadsTheAppsPreferences() throws {
        let suite = "plainpost.tests.alerts.\(UUID().uuidString)"
        let app = try XCTUnwrap(UserDefaults(suiteName: suite + ".app"))
        let own = try XCTUnwrap(UserDefaults(suiteName: suite + ".service"))
        defer {
            app.removePersistentDomain(forName: suite + ".app")
            own.removePersistentDomain(forName: suite + ".service")
        }
        let defaults = ServiceAlertDefaults(service: own, app: app)
        XCTAssertTrue(defaults.previewEnabled)
        XCTAssertTrue(defaults.soundsEnabled)
        app.set(false, forKey: PlainpostNotificationPreferenceKeys.newMailPreview)
        app.set(false, forKey: PlainpostNotificationPreferenceKeys.sounds)
        XCTAssertFalse(defaults.previewEnabled)
        XCTAssertFalse(defaults.soundsEnabled)

        XCTAssertNil(defaults.missedAlertedThrough)
        app.set(1_000.0, forKey: DeviceJobAlertPresenter.missedAlertedThroughKey)
        XCTAssertEqual(defaults.missedAlertedThrough, Date(timeIntervalSince1970: 1_000), "the app's, from before #95")
        defaults.missedAlertedThrough = Date(timeIntervalSince1970: 2_000)
        XCTAssertEqual(defaults.missedAlertedThrough, Date(timeIntervalSince1970: 2_000))
        XCTAssertEqual(app.double(forKey: DeviceJobAlertPresenter.missedAlertedThroughKey), 1_000, "the app's stays as it was")
    }

    /// Outside an app bundle (these tests) there is no notification center: the service posts nothing.
    func testNoSystemCenterOutsideAnAppBundle() {
        XCTAssertNil(SystemDeviceJobAlertCenter(bundle: .main, open: { _ in }))
    }
}

private final class OpenedURLs: @unchecked Sendable {
    private let lock = NSLock()
    private var _calls: [(url: URL, app: URL?)] = []
    var calls: [(url: URL, app: URL?)] { lock.withLock { _calls } }
    func append(_ url: URL, _ app: URL?) { lock.withLock { _calls.append((url, app)) } }
}

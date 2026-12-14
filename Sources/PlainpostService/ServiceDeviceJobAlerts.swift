import AppKit
import Foundation
import PlainpostCore
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostProtocolTypes
@preconcurrency import UserNotifications

/// The Mac service's alerts for this Mac's Send Later and follow-ups (#95; owner decision 2026-11-22). The service's
/// writer core runs those jobs and the service outlives the app, so it posts their alerts itself, under its own
/// bundle (a second "PlainpostService" entry in System Settings › Notifications), and the app posts none: one
/// source, right with the app quit. What to alert is `DeviceJobAlertPresenter`'s (PlainpostCore); this is the shell:
/// when to read the jobs again, the system's notification center, and handing a tap to the app.
///
/// The presenter reads the core's jobs at start (the launch cleanup), at the core's `JobFailed`/`JobLate`
/// (`JobsChanged`) and `JobDue`, and after each request that schedules, changes or cancels a job (the app's, or the
/// CLI's, through `performCoreRequest`). A `JobDue` without `notify` (a reply, a Dismiss, a hand-off) takes the
/// follow-up's alert back at once.
final class ServiceDeviceJobAlerts: @unchecked Sendable {
    /// The core-api-v1 requests after which this Mac's jobs may have changed.
    static let jobRequestKinds: Set<String> = ["ScheduleMail", "UpdateScheduledMail", "CancelScheduledMail", "ScheduleJob", "CancelJob"]
    /// Scheduling requests are small; a larger envelope (a draft with its attachments) is never one, and isn't parsed.
    static let largestJobRequest = 256 * 1024

    private let makePresenter: @MainActor () -> DeviceJobAlertPresenter
    private let read: @MainActor () -> DeviceJobAlerts?
    @MainActor private var presenter: DeviceJobAlertPresenter?

    init(makePresenter: @escaping @MainActor () -> DeviceJobAlertPresenter, read: @escaping @MainActor () -> DeviceJobAlerts?) {
        self.makePresenter = makePresenter
        self.read = read
    }

    /// Starts following the jobs: reads them now, so alerts for jobs that ended while the service wasn't running go
    /// and live ones get theirs.
    @MainActor
    func start() async {
        let presenter = presenter ?? makePresenter()
        self.presenter = presenter
        await presenter.follow(read)
    }

    /// One writer-core event (`CoreMailEngine.observeEvents`).
    @MainActor
    func handle(_ event: CoreAPIV1.CoreEvent) async {
        guard let presenter else { return }
        switch event {
        case .jobDue(let due):
            await presenter.jobDue(jobID: due.jobID, notify: due.notify)
            await presenter.refresh()
        case .jobFailed, .jobLate:
            await presenter.refresh()
        default:
            break
        }
    }

    /// A core request the service answered: one that may have changed a job reads the jobs again, after the answer
    /// went back (asking for permission may wait on the person).
    @discardableResult
    func requestAnswered(_ envelope: Data) -> Task<Void, Never>? {
        guard Self.mayChangeJobs(envelope) else { return nil }
        return Task { @MainActor [weak self] in await self?.presenter?.refresh() }
    }

    /// `requestAnswered`, as the core request handler's hook.
    var coreRequestAnswered: @Sendable (Data) -> Void {
        { [weak self] data in _ = self?.requestAnswered(data) }
    }

    static func mayChangeJobs(_ envelope: Data) -> Bool {
        guard envelope.count <= largestJobRequest,
              let probe = try? JSONDecoder().decode(KindProbe.self, from: envelope) else { return false }
        return jobRequestKinds.contains(probe.request.kind)
    }

    private struct KindProbe: Decodable {
        struct Request: Decodable { let kind: String }
        let request: Request
    }

    func observe(_ engine: CoreMailEngine) {
        engine.observeEvents { [weak self] event in
            switch event {
            case .jobDue, .jobFailed, .jobLate: Task { @MainActor in await self?.handle(event) }
            default: break
            }
        }
    }

    /// The running service's: the system's notification center (nil outside an app bundle, and then nothing is
    /// posted), the app's preferences, and the core's jobs through the store.
    static func production(engine: CoreMailEngine, store: SQLiteMailStore, bundle: Bundle = .main) -> ServiceDeviceJobAlerts? {
        let handoff = ServiceAlertTapHandoff(serviceBundleURL: bundle.bundleURL)
        guard let center = SystemDeviceJobAlertCenter(bundle: bundle, open: { handoff.open($0) }) else { return nil }
        let defaults = ServiceAlertDefaults(appBundleIdentifier: handoff.appBundleIdentifier)
        let alerts = ServiceDeviceJobAlerts(
            makePresenter: {
                DeviceJobAlertPresenter(
                    center: center,
                    // The account's Inbox notification policy, as the app's alerts ask (None: no alert).
                    alerts: { ((try? store.inboxNotificationPolicy(accountID: $0)) ?? .default) != .none },
                    previewEnabled: { defaults.previewEnabled },
                    soundEnabled: { defaults.soundsEnabled },
                    missedAlertedThrough: { defaults.missedAlertedThrough },
                    setMissedAlertedThrough: { defaults.missedAlertedThrough = $0 })
            },
            read: { readJobs(store) })
        alerts.observe(engine)
        Task { @MainActor in await alerts.start() }
        return alerts
    }

    /// This Mac's job alerts, from the core's jobs (nil: the read failed).
    static func readJobs(_ store: SQLiteMailStore) -> DeviceJobAlerts? {
        guard let jobs = try? store.coreReads().jobs(.init(states: DeviceJobAlerts.jobStates)) else { return nil }
        return DeviceJobAlerts(jobs: jobs) { draftID in (try? store.draft(id: draftID))?.subject }
    }
}

/// The app's notification preferences (Settings › Notifications writes them in the app's defaults) and the newest
/// missed Send Later alerted, which the service keeps in its own, starting from the app's (it kept it before #95).
final class ServiceAlertDefaults: @unchecked Sendable {
    private let service: UserDefaults
    private let app: UserDefaults?

    init(service: UserDefaults = .standard, app: UserDefaults?) {
        self.service = service
        self.app = app
    }

    convenience init(appBundleIdentifier: String) {
        self.init(app: UserDefaults(suiteName: appBundleIdentifier))
    }

    var previewEnabled: Bool { app.map { PlainpostNotificationPreferenceKeys.isOn(PlainpostNotificationPreferenceKeys.newMailPreview, in: $0) } ?? true }
    var soundsEnabled: Bool { app.map { PlainpostNotificationPreferenceKeys.isOn(PlainpostNotificationPreferenceKeys.sounds, in: $0) } ?? true }

    var missedAlertedThrough: Date? {
        get {
            let key = DeviceJobAlertPresenter.missedAlertedThroughKey
            let seconds = service.double(forKey: key)
            if seconds > 0 { return Date(timeIntervalSince1970: seconds) }
            let appSeconds = app?.double(forKey: key) ?? 0
            return appSeconds > 0 ? Date(timeIntervalSince1970: appSeconds) : nil
        }
        set {
            guard let newValue else { return }
            service.set(newValue.timeIntervalSince1970, forKey: DeviceJobAlertPresenter.missedAlertedThroughKey)
        }
    }
}

/// How the service hands a tap on its alert to the app: it opens the alert's `plainpost-alert:` URL with the app
/// that contains it (`Plainpost.app/Contents/Library/Helpers/PlainpostService.app`), which launches the app when it
/// is quit and brings it forward when it runs. A service outside an app (a development build) opens the URL with
/// whichever app claims the scheme.
struct ServiceAlertTapHandoff: Sendable {
    /// The app this service is inside, if it is.
    let appURL: URL?
    private let openURL: @Sendable (URL, URL?) -> Void

    static let defaultAppBundleIdentifier = "com.marynavdovenko.Plainpost"

    init(serviceBundleURL: URL, openURL: @escaping @Sendable (URL, URL?) -> Void = ServiceAlertTapHandoff.workspaceOpen) {
        appURL = Self.containingApp(of: serviceBundleURL)
        self.openURL = openURL
    }

    var appBundleIdentifier: String {
        appURL.flatMap { Bundle(url: $0)?.bundleIdentifier } ?? Self.defaultAppBundleIdentifier
    }

    /// `…/Plainpost.app` for `…/Plainpost.app/Contents/Library/Helpers/PlainpostService.app`; nil otherwise.
    static func containingApp(of serviceBundleURL: URL) -> URL? {
        let helpers = serviceBundleURL.standardizedFileURL.deletingLastPathComponent()
        let library = helpers.deletingLastPathComponent()
        let contents = library.deletingLastPathComponent()
        let app = contents.deletingLastPathComponent()
        guard serviceBundleURL.pathExtension == "app", helpers.lastPathComponent == "Helpers",
              library.lastPathComponent == "Library", contents.lastPathComponent == "Contents",
              app.pathExtension == "app" else { return nil }
        return app
    }

    /// Opens the tap's URL in the app; the URL it opened.
    @discardableResult
    func open(_ tap: DeviceJobAlertTap) -> URL {
        let url = tap.url
        openURL(url, appURL)
        return url
    }

    static let workspaceOpen: @Sendable (URL, URL?) -> Void = { url, appURL in
        guard let appURL else {
            NSWorkspace.shared.open(url)
            return
        }
        let configuration = NSWorkspace.OpenConfiguration()
        configuration.activates = true
        NSWorkspace.shared.open([url], withApplicationAt: appURL, configuration: configuration) { _, error in
            // The app couldn't be opened from where the service found it (moved mid-run): any app claiming the scheme.
            if error != nil { NSWorkspace.shared.open(url) }
        }
    }
}

/// The service's `UNUserNotificationCenter` for this Mac's job alerts. Its delegate hands a tap to the app.
final class SystemDeviceJobAlertCenter: NSObject, DeviceJobAlertPosting, UNUserNotificationCenterDelegate, @unchecked Sendable {
    static let soundResourceName = "PlainpostNotification.caf"

    private let center: UNUserNotificationCenter
    /// The app's alert sound, when the packaged service carries it; else the system's.
    private let sound: UNNotificationSound
    private let open: @Sendable (DeviceJobAlertTap) -> Void

    /// Nil outside an app bundle (SwiftPM tests, a bare executable): the system has no notification center for it.
    init?(bundle: Bundle = .main, open: @escaping @Sendable (DeviceJobAlertTap) -> Void) {
        guard bundle.bundleURL.pathExtension == "app" else { return nil }
        center = .current()
        sound = bundle.url(forResource: Self.soundResourceName, withExtension: nil) != nil
            ? UNNotificationSound(named: UNNotificationSoundName(Self.soundResourceName)) : .default
        self.open = open
        super.init()
        center.delegate = self
        // No actions: a tap opens the app, where the draft's Send Now and the follow-up's Dismiss are.
        center.setNotificationCategories([
            UNNotificationCategory(identifier: DeviceJobAlertPresenter.followUpCategory, actions: [], intentIdentifiers: []),
            UNNotificationCategory(identifier: DeviceJobAlertPresenter.missedSendCategory, actions: [], intentIdentifiers: []),
        ])
    }

    func authorization() async -> DeviceJobAlertAuthorization {
        switch await center.notificationSettings().authorizationStatus {
        case .authorized, .provisional, .ephemeral: .authorized
        case .notDetermined: .notDetermined
        default: .denied
        }
    }

    func requestAuthorization() async -> Bool {
        (try? await center.requestAuthorization(options: [.alert, .sound])) ?? false
    }

    func add(_ alert: DeviceJobAlert) async throws {
        let content = UNMutableNotificationContent()
        content.title = alert.title
        content.body = alert.body
        content.categoryIdentifier = alert.categoryIdentifier
        content.userInfo = alert.tap.userInfo
        if alert.playsSound { content.sound = sound }
        let trigger = alert.date.map {
            UNCalendarNotificationTrigger(
                dateMatching: Calendar.current.dateComponents([.year, .month, .day, .hour, .minute, .second], from: $0), repeats: false)
        }
        try await center.add(UNNotificationRequest(identifier: alert.id, content: content, trigger: trigger))
    }

    func remove(ids: [String]) async {
        center.removePendingNotificationRequests(withIdentifiers: ids)
        center.removeDeliveredNotifications(withIdentifiers: ids)
    }

    func pendingIDs() async -> [String] {
        await center.pendingNotificationRequests().map(\.identifier)
    }

    func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse,
                                withCompletionHandler completionHandler: @escaping () -> Void) {
        if let tap = DeviceJobAlertTap(userInfo: response.notification.request.content.userInfo) { open(tap) }
        completionHandler()
    }

    func userNotificationCenter(_ center: UNUserNotificationCenter, willPresent notification: UNNotification,
                                withCompletionHandler completionHandler: @escaping (UNNotificationPresentationOptions) -> Void) {
        // The service has no window: an alert always shows.
        completionHandler([.banner, .list, .sound])
    }
}

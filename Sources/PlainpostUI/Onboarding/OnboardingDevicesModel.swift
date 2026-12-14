import Combine
import Foundation
import PlainpostCore
#if os(iOS)
import UIKit
#endif

/// Your iPhone and this Mac: which mail alerts (one choice for every account), the system
/// permission (asked from here, once), the iPhone code, Plainpost as the default mail app and
/// the privacy promise.
@MainActor
public final class OnboardingDevicesModel: ObservableObject {
    /// The code block: the add-a-device join code with Plainpost Sync, else a download code
    /// once the App Store link exists, else nothing.
    public enum QRCode: Equatable {
        case hidden
        case join
        case download(URL)
    }

    /// This device's Sync membership and its add-a-device code, shown on the page.
    public struct JoinCodeHooks {
        public let hasMembership: @MainActor () -> Bool
        public let start: @MainActor () -> Void
        public let stop: @MainActor () -> Void

        public init(
            hasMembership: @escaping @MainActor () -> Bool,
            start: @escaping @MainActor () -> Void,
            stop: @escaping @MainActor () -> Void
        ) {
            self.hasMembership = hasMembership
            self.start = start
            self.stop = stop
        }

        public static var none: JoinCodeHooks { JoinCodeHooks(hasMembership: { false }, start: {}, stop: {}) }
    }

    @Published public private(set) var policy: InboxNotificationPolicy = .default
    @Published public private(set) var policyError: String?
    @Published public private(set) var isDefaultMailApp = false
    @Published public private(set) var defaultMailError: String?
    @Published public private(set) var isMakingDefault = false

    let permission: NotificationPermissionModel
    private let splits: InboxSplitsModel
    private let defaultMailApp: any DefaultMailAppSetting
    private let code: JoinCodeHooks
    private let iPhoneApp: URL?
    private var showsCode = false
    private var permissionChanges: AnyCancellable?

    init(
        splits: InboxSplitsModel,
        permission: NotificationPermissionModel,
        defaultMailApp: any DefaultMailAppSetting,
        code: JoinCodeHooks,
        iPhoneApp: URL? = OnboardingDevicesModel.defaultIPhoneApp
    ) {
        self.splits = splits
        self.permission = permission
        self.defaultMailApp = defaultMailApp
        self.code = code
        self.iPhoneApp = iPhoneApp
        permissionChanges = permission.objectWillChange.sink { [weak self] _ in self?.objectWillChange.send() }
    }

    /// The download code's link: the Mac shows one; an iPhone is already the iPhone.
    static var defaultIPhoneApp: URL? {
        #if os(iOS)
        nil
        #else
        PlainpostLinks.iPhoneApp
        #endif
    }

    /// Where Open Settings goes once notifications were refused: this app's page in Settings on
    /// an iPhone, the Notifications pane of System Settings on a Mac.
    static var notificationSettingsURL: URL? {
        #if os(iOS)
        URL(string: UIApplication.openNotificationSettingsURLString)
        #else
        URL(string: notificationSettingsMacURL)
        #endif
    }

    static let notificationSettingsMacURL = "x-apple.systempreferences:com.apple.Notifications-Settings.extension"

    public var qrCode: QRCode {
        if code.hasMembership() { return .join }
        if let iPhoneApp { return .download(iPhoneApp) }
        return .hidden
    }

    public var notificationsOn: Bool { permission.status == .authorized }
    /// Refused before: only System Settings can change it now.
    public var notificationsDenied: Bool { permission.status == .denied }

    /// The page showed: reads where things stand and shows the iPhone code. Never asks for
    /// permission and changes nothing.
    public func appear() async {
        if let shared = splits.sharedNotificationPolicy() { policy = shared }
        isDefaultMailApp = defaultMailApp.isDefault
        if qrCode == .join, !showsCode {
            showsCode = true
            code.start()
        }
        await permission.refresh()
    }

    /// The page went: the code it showed is withdrawn.
    public func disappear() {
        guard showsCode else { return }
        showsCode = false
        code.stop()
    }

    /// The app came back to the front (System Settings may have changed something).
    public func refresh() async {
        isDefaultMailApp = defaultMailApp.isDefault
        await permission.refresh()
    }

    /// Notify me about: applied to every account at once.
    public func choose(_ policy: InboxNotificationPolicy) {
        do {
            try splits.setNotificationPolicyForEveryAccount(policy)
            self.policy = policy
            policyError = nil
        } catch {
            policyError = OnboardingCopy.Devices.policyFailed
        }
    }

    /// Turn On Notifications: the system prompt, asked only when it never was.
    public func turnOnNotifications() async {
        await permission.enable()
    }

    public func makeDefault() async {
        guard !isMakingDefault else { return }
        isMakingDefault = true
        defer { isMakingDefault = false }
        do {
            try await defaultMailApp.makeDefault()
            isDefaultMailApp = defaultMailApp.isDefault
            defaultMailError = isDefaultMailApp ? nil : OnboardingCopy.Devices.defaultMailFailed
        } catch {
            isDefaultMailApp = defaultMailApp.isDefault
            // Declining macOS's own confirmation isn't a failure.
            let cancelled = (error as? CocoaError)?.code == .userCancelled
            defaultMailError = isDefaultMailApp || cancelled ? nil : OnboardingCopy.Devices.defaultMailFailed
        }
    }
}

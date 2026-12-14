#if os(macOS)
import AppKit
#else
import UIKit
#endif
import SwiftUI

/// Settings › General, one page for the Mac and the iPhone: Appearance (and the Mac's shortcut
/// hints), what follows marking Done (not on the iPad, whose reader doesn't follow it), Open at
/// Login (the Mac's), the default mail app where this build can be one, and Replay the tour.
struct GeneralSettingsPage: View {
    @AppStorage(AppearancePreference.storageKey) private var appearance: AppearancePreference = .system
    @AppStorage(HintStripContent.visibleStorageKey) private var showsHints = true
    @AppStorage(AfterDonePreference.storageKey) private var afterDone: AfterDonePreference = .next
    @Environment(\.replayTour) private var replayTour
    @Environment(\.replayTourAvailable) private var replayTourAvailable
    @Environment(\.plainpostLoginItemModel) private var loginItem

    var body: some View {
        SettingsPage(.general) {
            FormSection(GeneralSettingsCopy.appearanceHeader) {
                FormPicker(GeneralSettingsCopy.appearance, selection: $appearance,
                           options: AppearancePreference.allCases.map { FormPickerOption($0, $0.title) },
                           identifier: "settings.general.appearance")
                if GeneralSettingsCopy.offersShortcutHints {
                    FormToggle(GeneralSettingsCopy.showHints, isOn: $showsHints, identifier: "settings.general.hints")
                }
            }
            if GeneralSettingsCopy.offersAfterDone {
                FormSection(GeneralSettingsCopy.mailHeader) {
                    FormPicker(GeneralSettingsCopy.afterDone, selection: $afterDone,
                               options: AfterDonePreference.allCases.map { FormPickerOption($0, $0.title) },
                               identifier: "settings.general.afterDone")
                }
            }
            if let loginItem {
                LoginItemSection(model: loginItem)
            }
            if DefaultMailAppRow.isOffered {
                FormSection(OnboardingCopy.Devices.defaultMailTitle, footer: OnboardingCopy.Devices.defaultMailLead) {
                    DefaultMailAppRow()
                }
            }
            if let replayTour {
                FormSection(GeneralSettingsCopy.tourHeader, footer: GeneralSettingsCopy.replayTourFooter) {
                    FormActionRow(OnboardingCopy.Tutorial.replayTour) {
                        FormButton(GeneralSettingsCopy.replayTourButton, identifier: "settings.general.replayTour") {
                            GeneralSettingsCopy.runReplayTour(replayTour)
                        }
                        .disabled(!replayTourAvailable)
                    }
                }
            }
        }
    }

    /// Only the iPhone's conversation follows "After marking Done" (the Mac's always does).
    static func showsAfterDone(isPhone: Bool) -> Bool { isPhone }
}

/// The default mail app, where this build can be one: the Mac makes Plainpost the default in
/// place and says when it is; the iPhone opens the Settings app, where iOS keeps the choice.
private struct DefaultMailAppRow: View {
    #if os(macOS)
    @State private var isDefault = DefaultMailApp.current.isDefault
    @State private var error: String?
    #else
    @Environment(\.openURL) private var openURL
    #endif

    static var isOffered: Bool {
        #if os(macOS)
        true
        #else
        MobileMailClientEntitlement.isGranted
        #endif
    }

    var body: some View {
        #if os(macOS)
        Group {
            if isDefault {
                FormStatus(.ok, OnboardingCopy.Devices.isDefaultMailApp)
                    .accessibilityIdentifier("settings.general.defaultMail.on")
            } else {
                FormActionRow(GeneralSettingsCopy.defaultMailRow) {
                    FormButton(GeneralSettingsCopy.makeDefault, role: .primary, identifier: "settings.general.defaultMail",
                               action: makeDefault)
                }
            }
            if let error {
                FormStatus(.error, error)
            }
        }
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didBecomeActiveNotification)) { _ in
            isDefault = DefaultMailApp.current.isDefault
        }
        #else
        FormActionRow(GeneralSettingsCopy.defaultMailRow) {
            FormButton(OnboardingCopy.Devices.openSystemSettings, identifier: "settings.general.defaultMail") {
                if let url = URL(string: UIApplication.openDefaultApplicationsSettingsURLString) { openURL(url) }
            }
        }
        #endif
    }

    #if os(macOS)
    private func makeDefault() {
        Task {
            let setting = DefaultMailApp.current
            do {
                try await setting.makeDefault()
                error = nil
            } catch {
                let cancelled = (error as? CocoaError)?.code == .userCancelled
                self.error = cancelled ? nil : OnboardingCopy.Devices.defaultMailFailed
            }
            isDefault = setting.isDefault
        }
    }
    #endif
}

private struct ReplayTourAvailableKey: EnvironmentKey {
    static let defaultValue = true
}

public extension View {
    /// Replay the tour, offered only while `onboarding` allows it (completed, with accounts,
    /// nothing under way).
    func replayTour(_ onboarding: OnboardingModel, run: @escaping @MainActor () -> Void) -> some View {
        modifier(ReplayTourEnvironment(onboarding: onboarding, run: run))
    }
}

private struct ReplayTourEnvironment: ViewModifier {
    @ObservedObject var onboarding: OnboardingModel
    let run: @MainActor () -> Void

    func body(content: Content) -> some View {
        content
            .environment(\.replayTour, run)
            .environment(\.replayTourAvailable, onboarding.canReplayTour)
    }
}

private struct ReplayTourKey: EnvironmentKey {
    static let defaultValue: (@MainActor () -> Void)? = nil
}

public extension EnvironmentValues {
    /// Settings › General › Replay the tour: the app starts the tour in a mail window.
    var replayTour: (@MainActor () -> Void)? {
        get { self[ReplayTourKey.self] }
        set { self[ReplayTourKey.self] = newValue }
    }

    var replayTourAvailable: Bool {
        get { self[ReplayTourAvailableKey.self] }
        set { self[ReplayTourAvailableKey.self] = newValue }
    }
}

enum GeneralSettingsCopy {
    static let makeDefault = "Make Default"
    static let appearanceHeader = "Appearance"
    /// The light/dark choice, under the Appearance header (a row named like its section repeated it).
    static let appearance = "Theme"
    static let showHints = "Show shortcut hints"
    static let mailHeader = "Mail"
    static let afterDone = "After marking Done"
    static let startupHeader = "Startup"
    static let tourHeader = "Tour"
    static let replayTourButton = "Replay Tour"
    static let defaultMailRow = "Open email links in Plainpost"
    static let openLoginItems = "Open Login Items Settings"
    #if os(macOS)
    static let replayTourFooter = "Shows the Done, Remind Me and Star shortcuts again."
    /// The Mac's keyboard shortcut hints; the iPhone has no keyboard strip.
    static let offersShortcutHints = true
    #else
    static let replayTourFooter = "Shows the Done and Remind Me swipes again."
    static let offersShortcutHints = false
    #endif
    static let openAtLogin = "Open Plainpost at login"
    static let openAtLoginFooter = "Plainpost starts hidden in the menu bar, so new-mail notifications keep arriving with no window open."

    /// After marking Done: the Mac's conversation always follows it; on iOS only the iPhone's (the iPad's reader doesn't).
    @MainActor static var offersAfterDone: Bool {
        #if os(macOS)
        true
        #else
        GeneralSettingsPage.showsAfterDone(isPhone: UIDevice.current.userInterfaceIdiom == .phone)
        #endif
    }

    /// Replay the tour. On the Mac, Settings closes and the tour runs over the mail window.
    @MainActor static func runReplayTour(_ replay: @MainActor () -> Void) {
        #if os(macOS)
        let settings = NSApp.keyWindow
        replay()
        settings?.close()
        #else
        replay()
        #endif
    }
}

/// Open Plainpost at login, as a toggle with its hint (and the Login Items button when macOS
/// wants approval).
private struct LoginItemSection: View {
    @ObservedObject var model: PlainpostLoginItemModel

    var body: some View {
        let presentation = model.presentation
        FormSection(GeneralSettingsCopy.startupHeader) {
            FormToggle(GeneralSettingsCopy.openAtLogin, isOn: Binding(
                get: { model.isEnabled },
                set: { enabled in Task { await model.setEnabled(enabled) } }
            ), identifier: "settings.general.openAtLogin")
            .disabled(!presentation.isToggleEnabled)
            if presentation.showsLoginItemsSettingsButton {
                FormActionRow {
                    FormButton(GeneralSettingsCopy.openLoginItems) { model.openLoginItemsSettings() }
                }
            }
        } footer: {
            Text(presentation.hint ?? GeneralSettingsCopy.openAtLoginFooter)
                .accessibilityIdentifier("settings.login-item.hint")
        }
        .task { await model.reconcile() }
    }
}


/// Settings › General › Appearance: follow macOS, or always Light or Dark. Stored under
/// `Plainpost.appearance`; the app applies it to `NSApp.appearance`.
public enum AppearancePreference: String, CaseIterable, Sendable {
    case system
    case light
    case dark

    public static let storageKey = "Plainpost.appearance"

    /// A missing or unknown stored value reads as System.
    public init(storedValue: String?) {
        self = storedValue.flatMap(Self.init(rawValue:)) ?? .system
    }

    public static func stored(in defaults: UserDefaults = .standard) -> AppearancePreference {
        AppearancePreference(storedValue: defaults.string(forKey: storageKey))
    }

    public var title: String {
        switch self {
        case .system: "System"
        case .light: "Light"
        case .dark: "Dark"
        }
    }

    /// Nil follows the system.
    public var colorScheme: ColorScheme? {
        switch self {
        case .system: nil
        case .light: .light
        case .dark: .dark
        }
    }

    #if os(macOS)
    /// Nil follows the system.
    public var appearance: NSAppearance? {
        switch self {
        case .system: nil
        case .light: NSAppearance(named: .aqua)
        case .dark: NSAppearance(named: .darkAqua)
        }
    }

    @MainActor
    public func apply(to application: NSApplication = .shared) {
        application.appearance = appearance
    }
    #endif
}

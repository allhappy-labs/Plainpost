import SwiftUI

/// Which single action a Contacts authorization state offers, if any.
enum ContactsAccessAction: Equatable {
    case allow, refresh, openSettings

    static func action(for authorization: ContactDirectoryAuthorization) -> ContactsAccessAction? {
        switch authorization {
        case .notDetermined: .allow
        case .authorized, .limited: .refresh
        case .denied, .restricted: .openSettings
        case .unavailable: nil
        }
    }

    /// How the Contacts row states the authorization: a check when Plainpost reads them, a
    /// warning when the system holds them back, a note otherwise.
    static func statusKind(for authorization: ContactDirectoryAuthorization) -> FormStatusKind {
        switch authorization {
        case .authorized: .ok
        case .limited, .denied, .restricted: .attention
        case .notDetermined, .unavailable: .note
        }
    }

    var title: String {
        switch self {
        case .allow: "Allow Access"
        case .refresh: "Refresh"
        case .openSettings: OnboardingCopy.Devices.openSystemSettings
        }
    }
}

enum PrivacySettingsCopy {
    static let siteIconCache = "Site icon cache"
    static let clearSiteIcons = "Clear Site Icons"
    static let mailFooter = "Site icons are fetched from the sender's domain."
    static let contactsFooter = "Contact details stay on this device."
}

/// The Privacy settings page: mail privacy (remote images, site icons) and the Apple
/// Contacts directory. Replaces the old Privacy panel, which also showed a static,
/// never-changing "always on" status list that carried no information.
struct PrivacySettingsPage: View {
    @AppStorage(PlainpostPrivacyPreference.blockRemoteImagesKey) private var blockRemoteImages = true
    @AppStorage(SiteIconPreference.fetchEnabledKey) private var fetchSiteIcons = true
    @Environment(\.mailSiteIconDirectory) private var siteIconDirectory
    @Environment(\.mailContactDirectorySnapshot) private var contacts
    @Environment(\.mailContactDirectoryModel) private var contactModel
    @Environment(\.openURL) private var openURL
    @Environment(\.plainpostSettingsHost) private var host
    @State private var isClearing = false

    var body: some View {
        SettingsPage(.privacy) {
            FormSection("Mail", footer: PrivacySettingsCopy.mailFooter) {
                FormToggle("Block remote images", isOn: $blockRemoteImages)
                FormToggle("Load site icons", isOn: $fetchSiteIcons)
                    .onChange(of: fetchSiteIcons) { _, enabled in
                        // New-mail notifications follow it too (off removes their site icons).
                        siteIconDirectory?.siteIconPreferenceChanged(enabled: enabled)
                    }
                FormActionRow(PrivacySettingsCopy.siteIconCache) {
                    FormButton(PrivacySettingsCopy.clearSiteIcons, isWorking: isClearing, identifier: "settings.privacy.clearSiteIcons") {
                        isClearing = true
                        Task {
                            await siteIconDirectory?.clear()
                            isClearing = false
                        }
                    }
                }
            }
            FormSection("Contacts", footer: PrivacySettingsCopy.contactsFooter) {
                let action = ContactsAccessAction.action(for: contacts.authorization)
                FormActionRow {
                    FormRow("Apple Contacts") {
                        FormStatus(ContactsAccessAction.statusKind(for: contacts.authorization), contacts.authorization.settingsLabel)
                    }
                    // One element: the name as its label, the state as its value.
                    .accessibilityElement(children: .ignore)
                    .accessibilityLabel("Apple Contacts")
                    .accessibilityValue(contacts.authorization.settingsLabel)
                } secondary: {
                    EmptyView()
                } primary: {
                    if let action {
                        FormButton(action.title, role: action == .allow ? .primary : .secondary,
                                   identifier: "settings.privacy.contacts.action") { perform(action) }
                    }
                }
            }
            if let mcpClients = host.mcpClients {
                MCPClientsSection(model: mcpClients)
            }
        }
    }

    private func perform(_ action: ContactsAccessAction) {
        switch action {
        case .allow: Task { await contactModel?.requestAccessAndRefresh() }
        case .refresh: Task { await contactModel?.refresh() }
        case .openSettings: openURL(Self.contactsSettingsURL)
        }
    }

    private static var contactsSettingsURL: URL {
        #if os(macOS)
        URL(string: "x-apple.systempreferences:com.apple.preference.security?Privacy_Contacts")!
        #else
        URL(string: "app-settings:")!
        #endif
    }
}

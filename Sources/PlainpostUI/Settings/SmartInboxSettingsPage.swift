import PlainpostAI
import PlainpostCore
import PlainpostOperations
import SwiftUI

#if os(iOS)
import UIKit
#endif

enum SmartInboxPageText {
    static func cutoffFooter(_ mode: SmartInboxMode) -> String? {
        guard let since = mode.newMailSince else { return nil }
        return "Mail from before \(since.formatted(.dateTime.month(.abbreviated).day())) isn't sorted."
    }

    static func status(mode: SmartInboxMode, processed: Int?, total: Int?, lowPowerPaused: Bool) -> String? {
        // With sorting Off there is nothing for Low Power Mode to pause.
        if lowPowerPaused, mode.isEnabled { return "Paused in Low Power Mode" }
        guard let processed, let total, total > 0 else { return nil }
        return "Sorting \(processed.formatted()) of \(total.formatted())"
    }
}

/// The AI settings page: the sort-mail choice, the AI model (Apple Intelligence,
/// or Anthropic, OpenAI or OpenRouter with the user's key and model), and the translation language. Replaces the old provider table, which surfaced
/// raw provider internals this page keeps private.
struct SmartInboxSettingsPage: View {
    @ObservedObject var settings: AIProviderSettingsViewModel
    @ObservedObject var translation: TranslationLanguageSettingsViewModel
    @ObservedObject var maintenance: MailMaintenanceViewModel
    @State private var confirmsResort = false
    @AppStorage(ThreadSummarySetting.key) private var showsSummaryLine = true
    @State private var isLanguagePickerPresented = false
    #if os(iOS)
    @Environment(\.openURL) private var openURL
    #endif

    private var summaryFooter: String {
        ThreadSummarySetting.footer(providerID: settings.selectedProviderID, modelID: settings.selectedRemoteModelID)
    }

    var body: some View {
        SettingsPage(.ai) {
            if aiRequiresNewerIOS {
                FormSection(footer: "AI features require iOS 26 or later on this device.") {}
            } else {
                smartInboxSection
                modelSection
                FormSection("Summary", footer: isAIOff ? nil : summaryFooter) {
                    FormToggle("Summary line under the subject", isOn: $showsSummaryLine,
                               identifier: "settings.ai.summaryLine")
                        .disabled(isAIOff)
                }
                if let autoDrafts = settings.autoDrafts {
                    AutoDraftsSettingsSection(
                        model: autoDrafts, providerID: settings.selectedProviderID, modelName: settings.selectedRemoteModelID
                    )
                }
                if let writerProfile = settings.writerProfile {
                    WriterProfileSection(model: writerProfile)
                }
                if let writingStyle = settings.writingStyle {
                    WritingStyleSection(coordinator: writingStyle)
                }
                translationSection
                if !isAIOff { AIUsageSettingsSection() }
            }
        }
        .confirmationDialog("Re-sort all mail?", isPresented: $confirmsResort) {
            Button("Re-sort All Mail") { Task { await maintenance.rerunSmartInbox() } }
        } message: {
            Text("Every message Smart Inbox covers is sorted again. Large mailboxes may take hours.")
        }
    }

    private var smartInboxSection: some View {
        FormSection("Smart Inbox", footer: SmartInboxPageText.cutoffFooter(settings.smartInboxMode)) {
            FormPicker(
                "Sort mail",
                selection: Binding(get: { SmartInboxModeChoice(settings.smartInboxMode) }, set: { settings.setSmartInboxMode($0) }),
                identifier: "settings.smartInbox.mode", optionTitle: \.title
            )
            // AI off: no AI sorting to choose; rules still sort.
            .disabled(isAIOff)

            if let status = SmartInboxPageText.status(
                mode: settings.smartInboxMode,
                processed: maintenance.smartInboxProgress?.processed,
                total: maintenance.smartInboxProgress?.total,
                lowPowerPaused: maintenance.isSmartInboxPausedForLowPower
            ) {
                FormValueRow("Status", value: status)
            }

            if settings.smartInboxEnabled, !isAIOff {
                FormActionRow("Sort all mail again", subtitle: "Large mailboxes may take hours.") {
                    FormButton("Re-sort All Mail…", identifier: "diagnostics.rerun-smart-inbox") { confirmsResort = true }
                        .disabled(!maintenance.canRerunSmartInbox)
                }
            }

            if let error = settings.smartInboxPolicyError {
                FormStatus(.error, error)
                    .accessibilityIdentifier("settings.smartInbox.error")
            }
        }
    }

    private var modelFooter: String? {
        if let remote = settings.selectedRemote { return remote.footer }
        if isAIOff { return "No AI features. Rules still sort your mail." }
        if let apple = settings.rows.first(where: \.isAppleSystemModel), apple.statusLabel != "Ready" { return apple.detail }
        return nil
    }

    @ViewBuilder private var modelSection: some View {
        FormSection("AI model", footer: modelFooter) {
            if settings.choosableRows.count > 1 {
                FormPicker(
                    "Provider",
                    selection: Binding(get: { settings.selectedProviderID }, set: { settings.selectProvider($0) }),
                    options: settings.choosableRows.map { FormPickerOption($0.id, $0.choiceTitle) },
                    identifier: "settings.ai.provider"
                )
            }
            if let remote = settings.selectedRemote {
                RemoteAIProviderFields(provider: remote, context: .settings)
                    .id(remote.id)
            } else if let apple = settings.rows.first(where: \.isAppleSystemModel), !isAIOff {
                FormValueRow("Apple Intelligence", value: apple.statusLabel)
                #if os(iOS)
                if apple.statusLabel != "Ready" {
                    FormButton("Open Settings") {
                        if let url = URL(string: UIApplication.openSettingsURLString) {
                            openURL(url)
                        }
                    }
                }
                #endif
            }
        }
    }

    /// The iPhone pushes the system's searchable language list; the Mac opens it in a popover by the row.
    private var translationSection: some View {
        FormSection("Translation") {
            #if os(iOS)
            FormLink("Translate messages to", value: translation.selectedOption.localizedName) {
                TranslationLanguagePage(viewModel: translation)
            }
            .accessibilityIdentifier("settings.ai.translation")
            #else
            FormChooser(
                "Translate messages to", value: translation.selectedOption.localizedName,
                isPresented: Binding(get: { isLanguagePickerPresented }, set: { presented in
                    if presented { translation.query = "" }
                    isLanguagePickerPresented = presented
                }),
                identifier: "settings.ai.translation"
            ) {
                TranslationLanguagePickerPopover(
                    viewModel: translation,
                    isPresented: $isLanguagePickerPresented
                )
            }
            #endif
        }
    }

    private var isAIOff: Bool { settings.selectedProviderID == AIProviderSelection.offProviderID }

    private var aiRequiresNewerIOS: Bool {
        #if os(iOS)
        !PlainpostAIGenerationPolicy.current
        #else
        false
        #endif
    }
}

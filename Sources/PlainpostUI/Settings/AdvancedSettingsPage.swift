import SwiftUI
import PlainpostOperations

#if os(macOS)
import AppKit
#else
import UIKit
#endif

/// Settings › Advanced (was Troubleshooting): manual sync, current and recent activity (no raw
/// IDs, provider/model internals, or attempt counters), the local audit log and AI Index Status
/// (the Mac opens it, with Agent Approvals, as a mail-window pane; the iPhone pushes it).
struct AdvancedSettingsPage: View {
    @ObservedObject var auditLog: AuditLogViewModel
    @ObservedObject var maintenance: MailMaintenanceViewModel
    @ObservedObject var accountSetup: AccountSetupViewModel
    /// The on-device index's state, for the iPhone's AI Index Status page.
    let aiIndexStatus: AIIndexStatusModel?
    @ObservedObject private var smartInboxActivity: SmartInboxActivityCoordinator
    @ObservedObject private var browserRegistrationStatus: BrowserNativeHostRegistrationStatus
    @Environment(\.plainpostSettingsHost) private var settingsHost
    @State private var follower = OperationsActivityFollower()

    init(
        auditLog: AuditLogViewModel,
        maintenance: MailMaintenanceViewModel,
        accountSetup: AccountSetupViewModel,
        aiIndexStatus: AIIndexStatusModel? = nil
    ) {
        self.auditLog = auditLog
        self.maintenance = maintenance
        self.accountSetup = accountSetup
        self.aiIndexStatus = aiIndexStatus
        self._smartInboxActivity = ObservedObject(wrappedValue: maintenance.smartInboxActivity)
        self._browserRegistrationStatus = ObservedObject(wrappedValue: auditLog.browserRegistrationStatus)
    }

    private var activeOperations: [OperationActivityRowModel] {
        Self.reconciledActiveOperations(
            auditLog.operationRows,
            smartInboxActivity: smartInboxActivity.presentation,
            smartInboxEnabled: maintenance.smartInboxEnabled
        )
    }

    /// Overlays the sidebar's live Smart Inbox progress onto the matching diagnostics row,
    /// and presents the Smart Inbox job as paused (with an explanatory detail) while Smart
    /// Inbox is turned off. Moved from the old `DiagnosticsPanel` unchanged.
    static func reconciledActiveOperations(
        _ rows: [OperationActivityRowModel],
        smartInboxActivity: SmartInboxActivityPresentation?,
        smartInboxEnabled: Bool = true
    ) -> [OperationActivityRowModel] {
        rows.filter(\.isActive).map { row in
            let disabled = !smartInboxEnabled && row.isSmartInboxOrganization
            guard let smartInboxActivity, row.id == smartInboxActivity.id else {
                return row.replacingActivityPresentation(
                    current: row.current, total: row.total, smartInboxDisabled: disabled
                )
            }
            return row.replacingActivityPresentation(
                current: smartInboxActivity.processed,
                total: smartInboxActivity.total,
                smartInboxDisabled: disabled
            )
        }
    }

    /// The last sync's outcome or progress beside Sync Now, in the kind the state carries.
    private var syncStatus: (kind: FormStatusKind, text: String)? {
        switch maintenance.syncState {
        case .idle: nil
        case .inProgress(let message): message.isEmpty ? nil : (.working, message)
        case .success(let message): message.isEmpty ? nil : (.ok, message)
        case .failure(let message): message.isEmpty ? nil : (.attention, message)
        }
    }

    var body: some View {
        SettingsPage(.advanced) {
            FormSection("Sync") {
                FormActionRow {
                    TimelineView(.periodic(from: .now, by: 30)) { context in
                        FormValueRow(
                            "Last sync",
                            value: MailLastSyncPolicy.description(of: maintenance.lastSuccessfulSyncAt, now: context.date)
                        )
                        .accessibilityIdentifier("troubleshooting.last-sync")
                    }
                } secondary: {
                    EmptyView()
                } primary: {
                    FormButton(
                        maintenance.syncButtonTitle, isWorking: maintenance.isSyncing, identifier: "diagnostics.sync-now"
                    ) { Task { await maintenance.syncNow() } }
                }
                if let syncStatus { FormStatus(syncStatus.kind, syncStatus.text) }
            }
            FormSection("Activity") {
                let active = activeOperations
                if active.isEmpty {
                    FormValueRow("Now", value: "Nothing running")
                } else {
                    ForEach(active) { OperationActivityFormRow(operation: $0) }
                }
                if auditLog.operationTotalCount > 0 {
                    FormLink("Recent Events") {
                        TroubleshootingRecentEventsPage(auditLog: auditLog)
                            .settingsPageChrome()
                    }
                    .accessibilityIdentifier("settings.advanced.recentEvents")
                }
            }
            AdvancedPlatformSections(auditLog: auditLog, aiIndexStatus: aiIndexStatus)
            // The mail engine's crashes and recovered errors, and their export (FFI-3): the same section on both apps.
            if let directory = settingsHost.coreDiagnosticsDirectory {
                MailEngineDiagnosticsSection(directory: directory)
            }
        }
        .task {
            await follower.follow {
                maintenance.refreshActivity()
                try? await auditLog.pollOperationsIfIdle()
            }
        }
    }
}

/// What differs by app on Advanced. Mac: the Agent rows (they open mail-window panes), the
/// audit log and data folder in Finder, and a browser extension that needs attention. iPhone:
/// AI Index Status (pushed; Agent Approvals is in the drawer) and Share Audit Log (an export made
/// only on the tap).
private struct AdvancedPlatformSections: View {
    @ObservedObject var auditLog: AuditLogViewModel
    let aiIndexStatus: AIIndexStatusModel?
    #if os(macOS)
    @Environment(\.openMailDestination) private var openMailDestination
    #else
    @State private var exportedAuditLogURL: URL?
    @State private var isPresentingShareSheet = false
    @State private var exportErrorMessage: String?
    #endif

    var body: some View {
        #if os(macOS)
        if let openMailDestination {
            FormSection("Agent") {
                FormLink("Agent Approvals") { openMailDestination(.approvalQueue) }
                    .accessibilityIdentifier("settings.advanced.approvals")
                FormLink("AI Index Status") { openMailDestination(.aiIndexStatus) }
                    .accessibilityIdentifier("settings.advanced.aiIndex")
            }
        }
        FormSection("Logs") {
            FormActionRow(AdvancedSettingsCopy.filesRow) {
                if let url = auditLog.auditLogURL {
                    FormButton("Open Audit Log") { NSWorkspace.shared.open(url) }
                }
            } primary: {
                FormButton("Show Data Folder in Finder") {
                    let folder = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
                        .appendingPathComponent("Plainpost", isDirectory: true)
                    try? FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
                    NSWorkspace.shared.activateFileViewerSelecting([folder])
                }
            }
        }
        let browser = auditLog.browserRegistrationDiagnostic
        if browser.needsAttention {
            FormSection("Browser extension") {
                FormStatus(.attention, browser.detail)
            }
        }
        #else
        if let aiIndexStatus {
            FormSection("Agent") {
                FormLink("AI Index Status") { AIIndexStatusWorkspace(status: aiIndexStatus) }
                    .accessibilityIdentifier("settings.advanced.aiIndex")
            }
        }
        if auditLog.canShareAuditLog {
            FormSection("Logs") {
                FormButton("Share Audit Log") { shareAuditLog() }
                if let exportErrorMessage {
                    FormStatus(.attention, exportErrorMessage)
                }
            }
            .onDisappear { AuditLogExport.clear() }
            .sheet(isPresented: $isPresentingShareSheet) {
                if let exportedAuditLogURL {
                    ActivityShareSheet(activityItems: [exportedAuditLogURL])
                }
            }
        }
        #endif
    }

    #if os(iOS)
    /// Generates the account-scoped export only now, on the explicit tap — never just
    /// because this page appeared — so at most one export ever sits on disk.
    private func shareAuditLog() {
        guard let exportAuditLog = auditLog.exportAuditLog else { return }
        do {
            exportedAuditLogURL = try exportAuditLog()
            exportErrorMessage = nil
            isPresentingShareSheet = true
        } catch {
            exportedAuditLogURL = nil
            exportErrorMessage = "Couldn't prepare the audit log."
        }
    }
    #endif
}

enum AdvancedSettingsCopy {
    static let filesRow = "Files on this Mac"
}

#if os(iOS)
private struct ActivityShareSheet: UIViewControllerRepresentable {
    let activityItems: [Any]

    func makeUIViewController(context: Context) -> UIActivityViewController {
        UIActivityViewController(activityItems: activityItems, applicationActivities: nil)
    }

    func updateUIViewController(_ controller: UIActivityViewController, context: Context) {}
}
#endif

struct TroubleshootingRecentEventsPage: View {
    @ObservedObject var auditLog: AuditLogViewModel
    @State private var follower = OperationsActivityFollower()

    private var recentOperations: [OperationActivityRowModel] {
        auditLog.operationRows.filter { !$0.isActive }
    }

    var body: some View {
        SettingsSubpage("Recent Events") {
            FormSection {
                ForEach(recentOperations) { OperationActivityFormRow(operation: $0) }
            }
            FormSection {
                // The range, then Newer and Older (on the iPhone each its own row).
                FormActionRow {
                    rangeStatus
                } secondary: {
                    FormButton("Newer", identifier: "DiagnosticsEventsNewer") {
                        Task { try? await auditLog.loadNewerOperations() }
                    }
                    .disabled(auditLog.isLoadingOperations || !auditLog.canLoadNewerOperations)
                } primary: {
                    FormButton("Older", identifier: "DiagnosticsEventsOlder") {
                        Task { try? await auditLog.loadOlderOperations() }
                    }
                    .disabled(auditLog.isLoadingOperations || !auditLog.canLoadOlderOperations)
                }
            }
        }
        .accessibilityIdentifier("DiagnosticsRecentEventsScroll")
        .task {
            await follower.follow { try? await auditLog.pollOperationsIfIdle() }
        }
    }

    @ViewBuilder private var rangeStatus: some View {
        if auditLog.isLoadingOperations {
            FormStatus(.working, "Loading…")
                .accessibilityIdentifier("DiagnosticsEventsLoading")
        } else {
            FormValueRow("Showing", value: auditLog.operationRangeLabel)
        }
    }
}

private extension OperationActivityRowModel {
    func replacingActivityPresentation(
        current: Int, total: Int?, smartInboxDisabled: Bool
    ) -> OperationActivityRowModel {
        OperationActivityRowModel(
            id: id,
            title: title,
            state: smartInboxDisabled ? .paused : state,
            phase: smartInboxDisabled ? "Paused" : phase,
            detail: detail,
            providerID: providerID,
            modelID: modelID,
            resultDetail: smartInboxDisabled
                ? "Smart Inbox is disabled. Turn it on to resume organizing."
                : resultDetail,
            isPartialFailure: isPartialFailure,
            isSmartInboxOrganization: isSmartInboxOrganization,
            current: current,
            total: total,
            createdAt: createdAt,
            updatedAt: updatedAt,
            attempt: attempt,
            maxAttempts: maxAttempts,
            terminalOccurrenceAt: terminalOccurrenceAt
        )
    }
}

#if os(macOS)
private struct OpenMailDestinationKey: EnvironmentKey {
    static let defaultValue: (@MainActor (PlainpostDestination) -> Void)? = nil
}

public extension EnvironmentValues {
    /// Settings › Advanced's Agent rows: the app shows the destination in a mail window.
    var openMailDestination: (@MainActor (PlainpostDestination) -> Void)? {
        get { self[OpenMailDestinationKey.self] }
        set { self[OpenMailDestinationKey.self] = newValue }
    }
}
#endif

import PlainpostAccountRuntime
import PlainpostNodeTransport
import SwiftUI
#if os(iOS)
import StoreKit
#endif
import UniformTypeIdentifiers

/// Settings › Plainpost Sync, on a hosted Node's page in place of the self-host status and Erase:
/// status, search inside messages, Finish connecting accounts, Download my data and Erase
/// Plainpost Sync. Every word comes from `PlainpostSyncCopy`.
struct PlainpostSyncSettingsSection<Notifications: View>: View {
    @ObservedObject var model: PlainpostSyncSettingsModel
    @ObservedObject private var sync: PlainpostSyncModel
    let nodeFeatures: Set<String>?
    /// The server's address, in the status card.
    var address: String?
    /// The page's Notifications, between the settings and the cards that leave or erase.
    private let notifications: Notifications
    @State private var exporting = false
    @State private var download: PlainpostSyncDataDownload?
    @State private var downloading = false

    init(
        model: PlainpostSyncSettingsModel, nodeFeatures: Set<String>?, address: String? = nil,
        @ViewBuilder notifications: () -> Notifications
    ) {
        self.model = model
        _sync = ObservedObject(wrappedValue: model.sync)
        self.nodeFeatures = nodeFeatures
        self.address = address
        self.notifications = notifications()
    }

    private var confirming: Binding<Bool> {
        Binding(get: { model.erase == .confirming }, set: { if !$0 { model.cancelErase() } })
    }

    var body: some View {
        Group {
            if model.showsEraseProgress {
                PlainpostSyncEraseProgressSection(model: model)
            } else {
                mainSection
            }
        }
        .task {
            await model.loadStatus()
            await model.sync.refreshBillingInSettings()
            await model.loadSearch()
            await model.sync.warningEmail.load()
            await model.sync.signInMethods.load()
            model.sync.followErase()
        }
        // A step-up for erase, the warning address, the billing portal or a sign-in method change.
        .sheet(item: Binding(get: { sync.settingsSignIn }, set: { if $0 == nil { sync.settingsSignInClosed() } })) { sheet in
            HostedSignInView(model: sheet)
                .padding(PlainpostTokens.Spacing.xl)
                #if os(macOS)
                .frame(width: 420)
                #else
                .presentationDetents([.medium, .large])
                #endif
        }
        .confirmationDialog(PlainpostSyncCopy.eraseTitle, isPresented: confirming, titleVisibility: .visible) {
            Button(PlainpostSyncCopy.eraseConfirm, role: .destructive) { model.requestErase() }
                .accessibilityIdentifier("plainpost-sync.settings.erase-confirm")
            if PlainpostSyncCopy.eraseOffersManage(model.sync.billing), model.sync.renewAction == .manageSubscriptions {
                Button(PlainpostSyncCopy.manage) { Task { await model.sync.perform(.manageSubscriptions) } }
                    .accessibilityIdentifier("plainpost-sync.settings.erase-manage")
            }
            Button(PlainpostSyncCopy.cancel, role: .cancel) { model.cancelErase() }
        } message: {
            Text(PlainpostSyncCopy.eraseConfirmation(billing: model.sync.billing))
        }
        // Leaving Settings is a no: a later visit never opens an erase nobody asked for.
        .onDisappear { model.cancelErase() }
        .fileExporter(isPresented: $exporting, document: download, contentType: .json, defaultFilename: PlainpostSyncDataDownload.filename) { _ in
            download = nil
        }
    }

    private var status: (kind: FormStatusKind, text: String) {
        switch model.hostedState {
        case "paused": (.attention, PlainpostSyncCopy.paused)
        case "suspended": (.error, PlainpostSyncCopy.accountSuspended)
        default: (.ok, PlainpostSyncCopy.statusOn)
        }
    }

    /// The dates and what can be done about them; Erase is a row of its own.
    @ViewBuilder
    private var lapseRows: some View {
        switch sync.lapseNotice {
        case .paused(let erasesAt):
            FormStatus(.attention, PlainpostSyncCopy.pausedDetail(erasesAt: erasesAt))
                .accessibilityIdentifier("plainpost-sync.settings.paused-detail")
            PlainpostSyncBillingFormRow(model: sync, action: sync.renewAction, label: PlainpostSyncCopy.renew, identifier: "plainpost-sync.settings.renew")
        case .grace(let pausesAt):
            FormStatus(.attention, PlainpostSyncCopy.grace(pausesAt: pausesAt))
                .accessibilityIdentifier("plainpost-sync.settings.grace")
            PlainpostSyncBillingFormRow(model: sync, action: sync.renewAction, label: PlainpostSyncCopy.updatePayment, identifier: "plainpost-sync.settings.update-payment")
        case .suspended:
            // The status line says it.
            EmptyView()
        case nil:
            planRows
        }
    }

    /// What was bought, with Manage. Nothing with billing off.
    @ViewBuilder
    private var planRows: some View {
        if let billing = sync.billing {
            ForEach(Array(PlainpostSyncCopy.planLines(billing).enumerated()), id: \.offset) { _, line in
                if line == PlainpostSyncCopy.payingTwice {
                    FormStatus(.attention, line)
                        .accessibilityIdentifier("plainpost-sync.settings.paying-twice")
                } else {
                    FormRow(line)
                        .accessibilityIdentifier("plainpost-sync.settings.plan")
                }
            }
            if billing.sources.contains(where: \.isLive) {
                ForEach(Array(sync.manageActions.enumerated()), id: \.offset) { index, action in
                    PlainpostSyncBillingFormRow(model: sync, action: action, label: PlainpostSyncCopy.manage, identifier: index == 0 ? "plainpost-sync.settings.manage" : "plainpost-sync.settings.manage-other")
                }
            }
        }
    }

    @ViewBuilder
    private var mainSection: some View {
        if let erasesAt = sync.startOverNotice {
            FormSection {
                FormStatus(.attention, PlainpostSyncCopy.startOverBanner(erasesAt: erasesAt))
                    .accessibilityIdentifier("plainpost-sync.settings.start-over-banner")
                if let message = sync.startOverMessage {
                    FormStatus(.error, message)
                        .accessibilityIdentifier("plainpost-sync.settings.start-over-message")
                }
                FormActionRow {
                    FormButton(PlainpostSyncCopy.keepMyData, role: .primary, identifier: "plainpost-sync.settings.keep-my-data") {
                        Task { await sync.keepMyData() }
                    }
                }
            }
        }
        FormSection(PlainpostSyncCopy.settingsTitle) {
            if let address {
                FormValueRow("Address", value: address)
                    .accessibilityIdentifier("sync-node.node-account.address")
            }
            FormRow(PlainpostSyncCopy.statusLabel) {
                FormStatus(status.kind, status.text)
                    .accessibilityIdentifier("plainpost-sync.settings.status")
            }
            .refreshesBootstrapManifestUpdate()
            // Linking another device needs a current account bootstrap manifest (#87).
            BootstrapManifestUpdateNotice()
            lapseRows
            if model.offersFinishConnecting {
                FormLink(PlainpostSyncCopy.finishConnecting) { sync.presentChecklist() }
                    .accessibilityIdentifier("plainpost-sync.settings.finish-connecting")
            }
        }
        .syncNodeSettingsGroup("plainpost-sync.settings")
        FormSection(PlainpostSyncCopy.searchSectionTitle,
                    footer: model.bodyIndexDefault ? PlainpostSyncCopy.searchOn : PlainpostSyncCopy.searchDefault) {
            FormToggle(PlainpostSyncCopy.searchTitle,
                       isOn: Binding(get: { model.bodyIndexDefault }, set: { value in Task { await model.setDefault(value) } }),
                       identifier: "plainpost-sync.settings.search-default")
            ForEach(model.searchRows) { row in
                FormPicker(
                    row.email,
                    selection: Binding(get: { row.override }, set: { value in Task { await model.setOverride(value, for: row.id) } }),
                    options: [
                        FormPickerOption(NodeSyncSearchOverride.inherit, PlainpostSyncCopy.sameAsDefault),
                        FormPickerOption(NodeSyncSearchOverride.on, PlainpostSyncCopy.overrideOn),
                        FormPickerOption(NodeSyncSearchOverride.off, PlainpostSyncCopy.overrideOff),
                    ],
                    identifier: "plainpost-sync.settings.search-account.\(row.id)")
            }
        }
        PlainpostSyncWarningEmailRows(model: model.sync.warningEmail)
        notifications
        HostedSignInMethodsSection(model: sync.signInMethods)
        FormSection {
            if nodeFeatures?.contains(NodeSyncCapabilities.dataExport) == true {
                // Export is admin only; a member is told why where the explanation goes.
                FormActionRow(PlainpostSyncCopy.downloadRowTitle,
                              subtitle: model.downloadAdminOnlyReason ?? PlainpostSyncCopy.downloadRowDetail) {
                    FormButton(PlainpostSyncCopy.downloadMyData, isWorking: downloading,
                               identifier: "plainpost-sync.settings.download") {
                        guard !downloading else { return }
                        downloading = true
                        Task {
                            download = await model.downloadData()
                            downloading = false
                            exporting = download != nil
                        }
                    }
                    .disabled(!model.canDownloadData)
                }
                if model.downloadAdminOnlyReason == nil, let message = model.downloadMessage {
                    FormStatus(.error, message)
                        .accessibilityIdentifier("plainpost-sync.settings.download-message")
                }
            }
            FormActionRow(PlainpostSyncCopy.eraseRowTitle, subtitle: PlainpostSyncCopy.eraseRowDetail) {
                FormButton(PlainpostSyncCopy.eraseRowButton, role: .destructive, isWorking: model.erase == .working,
                           identifier: "plainpost-sync.settings.erase") { model.confirmErase() }
            }
            if model.erase == .working {
                FormStatus(.working, PlainpostSyncCopy.erasing)
                    .accessibilityIdentifier("plainpost-sync.settings.erasing")
            } else if case .failed(let message) = model.erase {
                FormStatus(.error, message)
                    .accessibilityIdentifier("plainpost-sync.settings.erase-message")
            }
        }
    }
}

/// "Finishing up" while an erase is underway, then its confirmation (spec §7.5) until it is closed:
/// on the hosted Node's page, and on the page of a device that already left its erased Node.
struct PlainpostSyncEraseProgressSection: View {
    @ObservedObject var model: PlainpostSyncSettingsModel

    var body: some View {
        if case .done(let revokeGmail, let addAgain) = model.erase {
            FormSection(PlainpostSyncCopy.settingsTitle) {
                FormStatus(.ok, PlainpostSyncCopy.eraseDone)
                    .accessibilityIdentifier("plainpost-sync.settings.erase-done")
                if revokeGmail {
                    FormLink(PlainpostSyncCopy.revokeAppPassword, url: PlainpostSyncCopy.appPasswordsURL)
                        .accessibilityIdentifier("plainpost-sync.settings.revoke")
                }
                if model.offersMicrosoftPermissions {
                    FormLink(PlainpostSyncCopy.microsoftPermissionsPersonal, url: PlainpostSyncCopy.microsoftPermissionsPersonalURL)
                        .accessibilityIdentifier("plainpost-sync.settings.microsoft-personal")
                    FormLink(PlainpostSyncCopy.microsoftPermissionsWork, url: PlainpostSyncCopy.microsoftPermissionsWorkURL)
                        .accessibilityIdentifier("plainpost-sync.settings.microsoft-work")
                }
                ForEach(addAgain, id: \.self) { email in
                    FormStatus(.note, PlainpostSyncCopy.addAgain(email: email))
                        .accessibilityIdentifier("plainpost-sync.settings.add-again")
                }
                FormActionRow {
                    FormButton(PlainpostSyncCopy.done, role: .primary, identifier: "plainpost-sync.settings.erase-done-close") {
                        model.acknowledgeErase()
                    }
                }
            }
            .syncNodeSettingsGroup("plainpost-sync.settings")
        } else if model.erase == .finishingUp {
            FormSection(PlainpostSyncCopy.settingsTitle) {
                FormStatus(.working, PlainpostSyncCopy.eraseFinishing)
                    .accessibilityIdentifier("plainpost-sync.settings.erase-finishing")
            }
        }
    }
}

/// The page of a device without a Node: an erase it left its Node for still shows there (the
/// page's entry section follows it, `followErase()`).
struct PlainpostSyncLeftNodeEraseSection: View {
    @ObservedObject var model: PlainpostSyncSettingsModel

    init(sync: PlainpostSyncModel) {
        model = sync.settingsModel()
    }

    var body: some View {
        if case .failed(let message) = model.erase, model.followsErase {
            // The last read failed: say so, and read again on Try again.
            FormSection(PlainpostSyncCopy.settingsTitle) {
                FormStatus(.error, message)
                    .accessibilityIdentifier("plainpost-sync.settings.erase-message")
                FormActionRow {
                    FormButton(PlainpostSyncCopy.tryAgain, role: .primary, identifier: "plainpost-sync.settings.erase-retry") {
                        model.sync.followErase()
                    }
                }
            }
            .syncNodeSettingsGroup("plainpost-sync.settings")
        } else {
            PlainpostSyncEraseProgressSection(model: model)
        }
    }
}

/// Shows the sync model's settings model (one per sync model, so an erase outlives this page),
/// which reads the Node's mail accounts as they are now.
struct PlainpostSyncSettingsPanel<Notifications: View>: View {
    let nodeAccounts: [NodeMailAccount]
    let nodeFeatures: Set<String>?
    let address: String?
    private let notifications: Notifications
    @ObservedObject private var model: PlainpostSyncSettingsModel

    init(
        sync: PlainpostSyncModel, nodeAccounts: [NodeMailAccount], nodeFeatures: Set<String>?, address: String? = nil,
        @ViewBuilder notifications: () -> Notifications
    ) {
        self.nodeAccounts = nodeAccounts
        self.nodeFeatures = nodeFeatures
        self.address = address
        self.notifications = notifications()
        // The model reads the accounts as they are now; set before its first read.
        sync.settingsAccounts.value = nodeAccounts
        model = sync.settingsModel()
    }

    var body: some View {
        PlainpostSyncSettingsSection(model: model, nodeFeatures: nodeFeatures, address: address) { notifications }
            .task(id: nodeAccounts.map(\.providerIdentity)) {
                model.sync.settingsAccounts.value = nodeAccounts
                await model.loadSearch()
            }
    }
}

@MainActor
final class NodeAccountsBox {
    var value: [NodeMailAccount] = []
}

/// A billing action as a Settings row: a line of text where the action is only words, else the
/// button (Renew, Update Payment, Manage) as a kit action row.
struct PlainpostSyncBillingFormRow: View {
    @ObservedObject var model: PlainpostSyncModel
    let action: PlainpostSyncBillingAction
    let label: String
    let identifier: String

    var body: some View {
        switch action {
        case .none:
            EmptyView()
        case .text(let text):
            FormStatus(.note, text)
                .accessibilityIdentifier(identifier)
        default:
            FormActionRow {
                FormButton(label, identifier: identifier) { Task { await model.perform(action) } }
                    #if os(iOS)
                    .manageSubscriptionsSheet(isPresented: $model.showingManageSubscriptions)
                    #endif
            }
        }
    }
}

extension PlainpostSyncSettingsPanel where Notifications == EmptyView {
    /// The panel with no Notifications of the page's.
    init(sync: PlainpostSyncModel, nodeAccounts: [NodeMailAccount], nodeFeatures: Set<String>?) {
        self.init(sync: sync, nodeAccounts: nodeAccounts, nodeFeatures: nodeFeatures) { EmptyView() }
    }
}

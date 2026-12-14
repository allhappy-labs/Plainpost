import CoreImage
import CoreImage.CIFilterBuiltins
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
import PlainpostServiceIPC
import SwiftUI
import Vision
#if os(iOS) && canImport(VisionKit)
import VisionKit
#endif

/// The Sync Node page of a device whose Sync Node is its account (Batch 5): the overview,
/// setup-tool notices, Devices with Add a Device, the Node's mail accounts, the server and
/// its details, Notifications, and Erase. `nodeSettings` is the Node status the runtime
/// reports (storage, backups, updates), where it has one.
struct NodeAccountPageContent: View {
    @ObservedObject var model: NodeAccountPageModel
    var nodeSettings: SyncNodeSettingsViewModel?
    @Environment(\.plainpostSettingsHost) private var host

    private var isConnected: Bool {
        model.state?.membership == .member && model.state?.hasSession == true
    }

    var body: some View {
        SyncNodeOverviewSection(overview: model.overview(turnOnOffered: host.plainpostSync?.dependencies.turnOnOffered == true)) { action in
            NodeAccountActions.perform(action, model: model, sync: host.plainpostSync)
        }
        if case .failed(let message) = model.setUp {
            FormSection { NodeAccountMessageRow(message: message) }
        }
        if model.state?.membershipMissing == true {
            // Reconnect and Stop Using are the overview's own actions here: only what went wrong shows below it.
            if case .failed(let message) = model.reconnecting {
                FormSection { NodeAccountMessageRow(message: message) }
            }
            if case .failed(let message) = model.stopUsingActivity {
                FormSection { NodeAccountMessageRow(message: message) }
            }
        }
        if let notices = model.state?.notices, !notices.isEmpty {
            FormSection(notices.allSatisfy({ [.addedByRecoveryKey, .recoveryKeyAdded, .recoveryKeyRemoved].contains($0.kind) })
                        ? "Your recovery key" : "Changes from your server") {
                ForEach(Array(notices.enumerated()), id: \.offset) { _, notice in
                    FormStatus(.attention, NodeAccountCopy.notice(notice))
                        .accessibilityIdentifier("sync-node.node-account.notice")
                }
                FormActionRow {
                    FormButton("Dismiss", identifier: "sync-node.node-account.dismiss-notices") {
                        Task { await model.acknowledgeNotices() }
                    }
                }
            }
        }
        if model.serverForgotThisDevice() {
            // Only Stop Using and Set Up Again (the overview's) can work: no devices, recovery
            // key, notifications or Erase. The address says which server it was.
            if case .failed(let message) = model.stopUsingActivity {
                FormSection { NodeAccountMessageRow(message: message) }
            }
            if let address = model.state?.host {
                NodeAccountServerSection(address: address)
            }
        } else if isConnected {
            NodeAccountDevicesSection(model: model)
                .syncNodeRefreshesAccounts(host.syncNodeAccounts, move: host.syncNodeAccountMove)
            if host.syncNodeAccounts != nil || host.syncNodeAccountMove != nil {
                SyncNodeMailAccountsSection(nodeAccounts: host.syncNodeAccounts, move: host.syncNodeAccountMove)
            }
            PlainpostSyncRecoveryKeySection(model: model.recoveryKey, state: model.state, hosted: NodeWording.current.isHosted)
            if let sync = host.plainpostSync {
                NodeAccountHostedAwareSections(model: model, nodeSettings: nodeSettings, sync: sync, nodeAccounts: host.nodeMailAccounts)
            } else {
                NodeAccountSelfHostSections(model: model, nodeSettings: nodeSettings)
            }
        } else if model.offersStopUsing(), model.state?.membershipMissing != true {
            // Not connected (removed, erased, or no session here): this device can still let go.
            NodeAccountLeaveSection(model: model, offersErase: false)
        }
        NodeAccountMembershipsSection(model: model)
        SyncNodeFeaturesSection(list: SyncNodeFeatureList(mode: .advertise, hosted: NodeWording.current.isHosted))
    }
}

/// The server's address alone, where its status isn't shown (a hosted Node, a server that forgot
/// this device, no status yet).
struct NodeAccountServerSection: View {
    let address: String

    var body: some View {
        FormSection("Your server") {
            FormValueRow("Address", value: address)
                .accessibilityIdentifier("sync-node.node-account.address")
        }
    }
}

/// This device's memberships, once it holds more than one, and the warning when one mail address is in two of them.
struct NodeAccountMembershipsSection: View {
    @ObservedObject var model: NodeAccountPageModel

    var body: some View {
        let rows = model.membershipRows
        if !rows.isEmpty || model.sharedAddressWarning != nil {
            FormSection(NodeAccountCopy.membershipsTitle, footer: rows.isEmpty ? nil : NodeAccountCopy.membershipsFooter) {
                if let warning = model.sharedAddressWarning {
                    FormStatus(.attention, warning)
                        .accessibilityIdentifier("sync-node.node-account.shared-address")
                }
                if !rows.isEmpty {
                    // Choosing a membership shows it on the page; every action then acts on it (#76).
                    FormPicker(
                        NodeAccountCopy.membershipsTitle,
                        selection: Binding(
                            get: { rows.first(where: \.isShown)?.id ?? "" },
                            set: { id in
                                guard rows.first(where: \.isShown)?.id != id else { return }
                                Task { await model.showMembership(id) }
                            }),
                        options: rows.map { FormPickerOption($0.id, $0.title, subtitle: $0.detail) },
                        style: .inline, identifier: "sync-node.node-account.membership")
                        .accessibilityHint(NodeAccountCopy.membershipShowHint)
                }
            }
        }
    }
}

/// The self-hosted Node's status, Notifications, and Stop Using and Erase.
struct NodeAccountSelfHostSections: View {
    @ObservedObject var model: NodeAccountPageModel
    var nodeSettings: SyncNodeSettingsViewModel?

    var body: some View {
        if let nodeSettings {
            SyncNodeStatusSection(model: nodeSettings, allowsAdminActions: model.hasAdminActions, address: model.state?.host)
        } else if let address = model.state?.host {
            NodeAccountServerSection(address: address)
        }
        NodeAccountNotificationsSection(model: model)
        NodeAccountLeaveSection(model: model, offersErase: true)
    }
}

/// A hosted Node (it lists `hosted.v1`, or the device knows it is in Plainpost Sync's) shows
/// Plainpost Sync in place of the status and Erase; any other Node keeps its page.
struct NodeAccountHostedAwareSections: View {
    @ObservedObject var model: NodeAccountPageModel
    var nodeSettings: SyncNodeSettingsViewModel?
    @ObservedObject var sync: PlainpostSyncModel
    let nodeAccounts: [NodeMailAccount]

    var body: some View {
        let features = nodeSettings?.nodeFeatures
        if features?.contains(NodeSyncCapabilities.hosted) == true || sync.memberOfHostedNode {
            PlainpostSyncSettingsPanel(sync: sync, nodeAccounts: nodeAccounts, nodeFeatures: features, address: model.state?.host) {
                NodeAccountNotificationsSection(model: model)
            }
        } else {
            NodeAccountSelfHostSections(model: model, nodeSettings: nodeSettings)
        }
    }
}

/// "Set Up a Sync Node", "Join with a Code" and "Use a Recovery Key", for a device with no Sync
/// Node: one card of link rows on both apps (an icon tile, the title, a line on what it needs,
/// the chevron), as the page's devices are.
struct NodeAccountEntrySection: View {
    @ObservedObject var model: NodeAccountPageModel
    @Environment(\.plainpostSettingsHost) private var host

    var body: some View {
        if let sync = host.plainpostSync {
            // An erase this device left its Node for: "Finishing up", then the confirmation.
            PlainpostSyncLeftNodeEraseSection(sync: sync)
        }
        if let sync = host.plainpostSync, sync.dependencies.turnOnOffered {
            FormSection {
                FormLink(PlainpostSyncCopy.turnOn, icon: "icloud") { sync.present(.settings) }
                    .accessibilityIdentifier("plainpost-sync.turn-on")
            }
        }
        if model.offersReconnect {
            // This device still has its server's details: Reconnect, with the page's own prompt, picker and words.
            FormSection(footer: NodeAccountCopy.reconnectFromSetUpFooter(device: NodeAccountCopy.thisDevice, wording: .current)) {
                if model.reconnecting == .working {
                    FormStatus(.working, NodeAccountCopy.reconnectWorking)
                } else if case .failed(let message) = model.reconnecting {
                    NodeAccountMessageRow(message: message)
                }
                FormActionRow {
                    FormButton(SyncNodeOverview.Action.reconnectThisDevice.title, role: .primary,
                               isWorking: model.reconnecting == .working, identifier: "sync-node.entry.reconnect") {
                        Task { await model.reconnectThisDevice() }
                    }
                }
            }
            .syncNodeSettingsGroup("settings.sync-node.reconnect")
        }
        FormSection("Your own server", footer: NodeAccountCopy.entryFooter) {
            FormLink(NodeAccountCopy.entrySetUpTitle, subtitle: NodeAccountCopy.entrySetUpDetail, icon: "server.rack") {
                model.presentSetUpImporter()
            }
            .disabled(model.setUp == .working)
            .accessibilityIdentifier("sync-node.entry.set-up")
            FormLink(PlainpostSyncCopy.joinWithCode, subtitle: NodeAccountCopy.entryJoinDetail, icon: "qrcode.viewfinder") {
                model.presentJoin()
            }
            .accessibilityIdentifier("sync-node.entry.join")
            if model.dependencies.recoverDevice != nil {
                FormLink(PlainpostSyncCopy.useRecoveryKey, subtitle: NodeAccountCopy.entryRecoveryKeyDetail, icon: "key") {
                    model.useRecoveryKey.hostedOrigin = nil
                    model.isUseRecoveryKeyPresented = true
                }
                .accessibilityIdentifier("sync-node.entry.recovery-key")
            }
            if model.setUp == .working {
                FormStatus(.working, "Setting up your server…")
            } else if case .failed(let message) = model.setUp {
                NodeAccountMessageRow(message: message)
            }
            if model.join == .waiting {
                FormStatus(.working, "Waiting for approval on your other device…")
            }
        }
        .syncNodeSettingsGroup("settings.sync-node.node-account-entry")
        .sheet(isPresented: Binding(get: { model.isUseRecoveryKeyPresented }, set: { model.isUseRecoveryKeyPresented = $0 })) {
            PlainpostSyncUseRecoveryKeySheet(model: model.useRecoveryKey, hosted: false) {
                model.isUseRecoveryKeyPresented = false
                Task { await model.load() }
            }
        }
        .task {
            // An erase still underway is followed while this page shows (as at a launch).
            host.plainpostSync?.followErase()
            await model.refresh()
        }
    }
}

/// What the Node-account overview's actions do.
enum NodeAccountActions {
    @MainActor
    static func perform(_ action: SyncNodeOverview.Action, model: NodeAccountPageModel, sync: PlainpostSyncModel? = nil) {
        switch action {
        case .turnOnPlainpostSync: sync?.present(.settings)
        case .tryAgain: Task { await model.load() }
        case .setUpSyncNode: model.presentSetUpImporter()
        case .joinWithCode, .connectThisDevice: model.presentJoin()
        case .retry, .sendAgain: Task { await model.checkNow() }
        case .setUpAgain: model.presentSetUpImporter()
        case .stopUsingServer: model.presentStopUsing()
        case .reconnectThisDevice: Task { await model.reconnectThisDevice() }
        }
    }
}

/// What went wrong, as a form status row (or a line in a sheet).
struct NodeAccountMessageRow: View {
    let message: String

    var body: some View {
        FormStatus(.error, message)
            .accessibilityIdentifier("sync-node.node-account.message")
    }
}

// MARK: Devices

struct NodeAccountDevicesSection: View {
    @ObservedObject var model: NodeAccountPageModel
    @State private var selected: PlainpostNodeAccountState.Device?

    var body: some View {
        FormSection("Devices", footer: Self.footer(canChangeDevices: model.canChangeDevices)) {
            ForEach(model.state?.devices ?? []) { device in
                FormLink(TrustedDevicePresentation.name(device), action: { selected = device }) {
                    HStack(spacing: PlainpostTokens.Spacing.s) {
                        TrustedDeviceRow(device: device)
                        if model.removingDeviceID == device.id { ProgressView().controlSize(.small) }
                    }
                }
                .accessibilityIdentifier("sync-node.node-account.device.\(device.id)")
            }
            if let message = model.deviceMessage, model.addDevice == .idle {
                NodeAccountMessageRow(message: message)
            }
            if model.canChangeDevices {
                // The list's Add action, its last row.
                FormActionRow {
                    FormButton("Add a Device…", systemImage: "plus", identifier: "sync-node.node-account.add-device") {
                        Task { await model.startAddDevice() }
                    }
                }
            }
        }
        .syncNodeSettingsGroup("settings.sync-node.node-account-devices")
        .sheet(item: $selected) { device in
            NavigationStack {
                NodeAccountDeviceDestination(model: model, device: device, close: { selected = nil })
            }
            #if os(macOS)
            .frame(minWidth: 460, minHeight: 360)
            #endif
        }
    }

    static func footer(canChangeDevices: Bool, wording: NodeWording = .current) -> String {
        canChangeDevices
            ? wording.isHosted ? PlainpostSyncCopy.devicesFooter : "Devices that use this server. Add a Device shows a code your other device scans or opens."
            : "Devices can’t be added or removed until \(wording.yourNamePossessive) device list matches this one."
    }
}

private struct NodeAccountDeviceDestination: View {
    @ObservedObject var model: NodeAccountPageModel
    let device: PlainpostNodeAccountState.Device
    let close: () -> Void

    var body: some View {
        let current = model.state?.devices.first { $0.id == device.id }
        TrustedDeviceDetailPage(
            device: current ?? device,
            isRemoved: current == nil,
            isWorking: model.removingDeviceID == device.id,
            errorMessage: model.deviceMessage,
            showsRole: model.showsRoles,
            changeRole: model.canChangeRole(of: current ?? device) ? { role in Task { await model.changeRole(of: device, to: role) } } : nil,
            remove: model.canRemove(current ?? device) ? { Task { await model.remove(device) } } : nil
        )
        .toolbar {
            ToolbarItem(placement: .confirmationAction) {
                // form-kit-lint: allow (the sheet's navigation bar Done over a pushed-style subpage)
                Button("Done", action: close)
            }
        }
    }
}

// MARK: Notifications (Batch 7)

/// Notifications: one row with its status (a warning when stopped or not possible here) and what
/// Plainpost's push service includes under the title, then Turn On… / Turn Off. The explanation
/// is the footer.
struct NodeAccountNotificationsSection: View {
    @ObservedObject var model: NodeAccountPageModel

    var body: some View {
        if let row = NodeAccountNotificationsRow(
            model.notifications, offersTurnOnWhileTurningOff: model.notificationsOffersTurnOnWhileTurningOff
        ) {
            FormSection(footer: row.footer) {
                // Turning notifications on links this Node with Plainpost, which needs a current account bootstrap
                // manifest (#87).
                BootstrapManifestUpdateNotice()
                FormActionRow {
                    HStack(alignment: .center, spacing: FormMetrics.rowSpacing) {
                        FormRowLabel(NodeAccountCopy.notificationsTitle, subtitle: row.subtitle)
                            .accessibilityIdentifier("sync-node.node-account.notifications.included")
                        Spacer(minLength: 0)
                        FormStatus(row.status, row.statusText)
                            .accessibilityIdentifier("sync-node.node-account.notifications.state")
                    }
                } secondary: {
                    ForEach(row.actions.dropFirst(), id: \.self) { button($0) }
                } primary: {
                    if let first = row.actions.first { button(first) }
                }
                if let message = model.notificationsMessage {
                    NodeAccountMessageRow(message: message)
                }
            }
            .refreshesBootstrapManifestUpdate()
        }
    }

    private func button(_ action: NodeAccountNotificationsRow.Action) -> some View {
        FormButton(action.title, role: action.role, identifier: action.identifier) {
            Task {
                switch action {
                case .turnOff:
                    await model.turnOffNotifications()
                case .turnOn:
                    // On the Mac, once the add-on is on offer, Turn On buys it (a link that's on but
                    // without push). Otherwise it links again.
                    if case .on = model.notifications, let buyAddOn = model.buyPushAddOn {
                        await buyAddOn()
                    } else {
                        await model.turnOnNotifications()
                    }
                }
            }
        }
    }
}

// MARK: Stop Using and Erase

/// Stop Using This Server (this device lets go of its server, here alone) and, on your own
/// server, Erase Your Server: one card, each a described action row, Erase red on both apps.
/// The confirmations present from the page (`NodeAccountFlows`), never from this section: a
/// list redraws its sections, which would close a sheet attached here.
struct NodeAccountLeaveSection: View {
    @ObservedObject var model: NodeAccountPageModel
    let offersErase: Bool

    var body: some View {
        FormSection {
            FormActionRow(NodeAccountCopy.stopUsingRowTitle, subtitle: NodeAccountCopy.stopUsingFooter) {
                FormButton(NodeAccountCopy.stopUsingRowButton, isWorking: model.stopUsingActivity == .working,
                           identifier: "sync-node.node-account.stop-using") { model.presentStopUsing() }
            }
            if model.stopUsingActivity == .working {
                FormStatus(.working, "Stopping…")
            } else if case .failed(let message) = model.stopUsingActivity {
                NodeAccountMessageRow(message: message)
            }
            if offersErase {
                // Erase authorization is admin only; a member is told why where the explanation goes.
                FormActionRow(NodeAccountCopy.eraseRowTitle,
                              subtitle: model.canErase ? NodeAccountCopy.eraseExplanation : NodeAccountCopy.eraseAdminOnly) {
                    FormButton(NodeAccountCopy.eraseRowButton, role: .destructive, isWorking: model.erase == .working,
                               identifier: "sync-node.node-account.erase") { model.presentErase() }
                        .disabled(!model.canErase)
                }
                if model.erase == .working {
                    FormStatus(.working, "Erasing…")
                } else if case .failed(let message) = model.erase {
                    NodeAccountMessageRow(message: message)
                }
            }
        }
    }
}

// MARK: Add a Device

/// The code a connected device shows (§2.1): a QR code and the same link to share, a
/// 10-minute countdown, then the request to approve.
struct NodeAccountAddDeviceSheet: View {
    @ObservedObject var model: NodeAccountPageModel
    @Environment(\.plainpostSettingsHost) private var host
    #if os(iOS)
    @Environment(\.horizontalSizeClass) private var sizeClass
    #endif

    var body: some View {
        #if os(iOS)
        // At large text the code, its words and the buttons can outgrow the sheet: it scrolls then.
        ViewThatFits(in: .vertical) {
            sheet
            ScrollView { sheet }
        }
        #else
        sheet
        #endif
    }

    private var sheet: some View {
        VStack(spacing: PlainpostTokens.Spacing.l + PlainpostTokens.Spacing.xxs) {
            content
        }
        .padding(PlainpostTokens.Spacing.xxl)
        .frame(maxWidth: 440)
        #if os(macOS)
        .frame(width: 440)
        #endif
    }

    @ViewBuilder
    private var content: some View {
        switch model.addDevice {
        case .idle, .creating:
            LoadingRow("Making a code…")
            cancelButton
        case .showing(let code):
            Text("Add a Device").font(PlainpostTokens.Typography.sheetTitle)
            NodeJoinQRCodeView(text: code.url)
                .frame(width: 220, height: 220)
                .accessibilityLabel("Join code")
                .accessibilityIdentifier("sync-node.add-device.qr")
            NodeAccountCountdown(expiresAt: code.expiresAt)
            Text(Self.instructions(turnOnOffered: host.plainpostSync?.dependencies.turnOnOffered == true))
                .font(PlainpostTokens.Typography.callout)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .multilineTextAlignment(.center)
                .fixedSize(horizontal: false, vertical: true)
            shareRow(code)
            LoadingRow("Waiting for your other device…")
            cancelButton
        case .requested(_, let request):
            Image(systemName: request.platform == AccountPlatform.macos.rawValue ? "desktopcomputer" : request.platform == AccountPlatform.ios.rawValue ? "iphone" : "laptopcomputer.and.iphone")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.display))
                .foregroundStyle(.tint)
            NodeAccountJoinPrompt(request: request)
            if let message = model.deviceMessage {
                NodeAccountMessageRow(message: message)
            }
            ActionButtonRow {
                FormPrimaryAction("Don’t Allow", role: .secondary, identifier: "sync-node.add-device.deny") {
                    model.cancelAddDevice()
                }
                .keyboardShortcut(.cancelAction)
            } primary: {
                FormPrimaryAction("Approve", identifier: "sync-node.add-device.approve") {
                    Task { await model.approveJoin() }
                }
                .keyboardShortcut(.defaultAction)
            }
        case .approving(let request):
            LoadingRow("Adding \(request.label)…")
        case .approved(let request):
            Image(systemName: "checkmark.circle.fill").font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.display)).foregroundStyle(PlainpostTokens.Palette.statusSuccess)
            Text(request.existingMember ? "\(request.label) is connected again" : "\(request.label) was added")
                .font(PlainpostTokens.Typography.headline)
                .multilineTextAlignment(.center)
            doneButton
        case .expired:
            Text("The code expired").font(PlainpostTokens.Typography.headline)
            Text("Codes last 10 minutes and work once.").foregroundStyle(PlainpostTokens.Palette.secondaryText)
            FormPrimaryAction("Make a New Code", identifier: "sync-node.add-device.new-code") {
                Task { await model.startAddDevice() }
            }
            .keyboardShortcut(.defaultAction)
            cancelButton
        case .failed(let message):
            NodeAccountMessageRow(message: message)
            FormPrimaryAction("Try Again", identifier: "sync-node.add-device.retry") {
                Task { await model.startAddDevice() }
            }
            .keyboardShortcut(.defaultAction)
            cancelButton
        }
    }

    /// Share… and Copy Link. An iPhone stacks them full width, as every button group there
    /// (ActionButtonRow); elsewhere side by side while both fit whole, else one under the other,
    /// centred like the rest of the sheet (ActionButtonRow keeps a leading edge).
    @ViewBuilder
    private func shareRow(_ code: PlainpostNodeTrustReply.JoinCode) -> some View {
        #if os(iOS)
        if sizeClass == .compact {
            ActionButtonRow { shareButtons(code) } primary: { EmptyView() }
        } else {
            centredShareButtons(code)
        }
        #else
        centredShareButtons(code)
        #endif
    }

    private func centredShareButtons(_ code: PlainpostNodeTrustReply.JoinCode) -> some View {
        ViewThatFits(in: .horizontal) {
            HStack { shareButtons(code).fixedSize() }
            VStack(spacing: PlainpostTokens.Spacing.s) { shareButtons(code) }
        }
    }

    @ViewBuilder
    private func shareButtons(_ code: PlainpostNodeTrustReply.JoinCode) -> some View {
        if let url = URL(string: code.url) {
            FormShareAction(item: url, identifier: "sync-node.add-device.share")
        }
        FormPrimaryAction("Copy Link", role: .secondary, systemImage: "doc.on.doc", identifier: "sync-node.add-device.copy") {
            MailClipboard.copy(code.url)
        }
    }

    private var cancelButton: some View {
        FormPrimaryAction("Cancel", role: .secondary, identifier: "sync-node.add-device.cancel") { model.cancelAddDevice() }
            .keyboardShortcut(.cancelAction)
    }

    private var doneButton: some View {
        FormPrimaryAction("Done", identifier: "sync-node.add-device.done") { model.cancelAddDevice() }
            .keyboardShortcut(.defaultAction)
    }

    /// How the other device joins: Settings › Sync Node on your own server; on a hosted one, Turn on
    /// where this build offers it, else Join with a Code alone.
    static func instructions(_ wording: NodeWording = .current, turnOnOffered: Bool) -> String {
        wording.isHosted
            ? (turnOnOffered ? PlainpostSyncCopy.addDeviceInstructions : PlainpostSyncCopy.addDeviceJoinInstructions)
            : "On your other device, open Plainpost, go to Settings, Plainpost Sync, and choose Join with a Code. Scan this code, or send the link with Share."
    }
}

/// "Olha's MacBook Pro (Mac) wants to join your Sync Node", with the device's name in bold.
struct NodeAccountJoinPrompt: View {
    let request: PlainpostNodeTrustReply.JoinRequest

    var body: some View {
        VStack(spacing: PlainpostTokens.Spacing.s) {
            (Text(request.label).bold() + Text(" (\(NodeAccountCopy.platformName(request.platform)))\(NodeAccountCopy.joinPromptTail())"))
                .font(PlainpostTokens.Typography.headline)
                .multilineTextAlignment(.center)
                .accessibilityLabel(NodeAccountCopy.joinPrompt(label: request.label, platform: request.platform))
                .accessibilityIdentifier("sync-node.add-device.prompt")
            Text(NodeAccountCopy.joinPromptDetail(existingMember: request.existingMember))
                .font(PlainpostTokens.Typography.callout)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .multilineTextAlignment(.center)
                .fixedSize(horizontal: false, vertical: true)
        }
    }
}

struct NodeAccountCountdown: View {
    let expiresAt: Date

    var body: some View {
        TimelineView(.periodic(from: .now, by: 1)) { context in
            Text(NodeAccountCopy.expiresIn(expiresAt.timeIntervalSince(context.date)))
                .font(PlainpostTokens.Typography.callout.monospacedDigit())
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .accessibilityIdentifier("sync-node.add-device.countdown")
        }
    }
}

/// A QR code for the join link, drawn with Core Image.
struct NodeJoinQRCodeView: View {
    let text: String

    var body: some View {
        if let image = NodeJoinQRCode.image(for: text) {
            Image(decorative: image, scale: 1)
                .interpolation(.none)
                .resizable()
                .scaledToFit()
                .padding(PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs)
                .background(.white, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous))
        } else {
            Image(systemName: "qrcode")
                .font(PlainpostTokens.Typography.glyph(80)) // illustration
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
        }
    }
}

enum NodeJoinQRCode {
    static func image(for text: String, scale: CGFloat = 8) -> CGImage? {
        let filter = CIFilter.qrCodeGenerator()
        filter.message = Data(text.utf8)
        filter.correctionLevel = "M"
        guard let output = filter.outputImage?.transformed(by: CGAffineTransform(scaleX: scale, y: scale)) else { return nil }
        return CIContext().createCGImage(output, from: output.extent)
    }
}

// MARK: Join with a Code

/// The new device's side (§2.1, §2.2): scan (iPhone), paste, or a shared link; then wait
/// for the other device to approve.
struct NodeAccountJoinSheet: View {
    @ObservedObject var model: NodeAccountPageModel
    /// Whose words the sheet uses: the Sync Node's (your own server), or Plainpost Sync's when the
    /// turn-on flow opens it for a hosted second device or this device's Node is hosted.
    var wording: NodeWording = .current
    @State private var text = ""
    @State private var isScanning = false
    @FocusState private var codeFocused: Bool

    var body: some View {
        FormSheet("Join with a Code", cancel: cancel, confirm: confirm, macWidth: 460, macHeight: 280) {
            content
        }
        #if os(iOS)
        .presentationDetents([.medium, .large])
        #endif
        #if os(iOS) && canImport(VisionKit)
        .sheet(isPresented: $isScanning) {
            NodeJoinCodeScanner { code in
                isScanning = false
                text = code
                Task { await model.join(code: code) }
            }
            .ignoresSafeArea()
        }
        #endif
    }

    /// One section a step: the code and how to get it, the server it joins, then where it stands.
    @ViewBuilder
    private var content: some View {
        switch model.join {
        case .idle, .failed:
            entry
        case .confirming(let link):
            let membership = model.state?.membership
            let lines = confirmation(link: link, replacesEnded: membership == .removed || membership == .erased)
            // The question is the row; what follows from it, the footer.
            FormSection(footer: lines.dropFirst().joined(separator: " ")) {
                FormRow(lines.first ?? "")
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("sync-node.join.confirmation")
        case .sending:
            FormSection { FormStatus(.working, wording.isHosted ? PlainpostSyncCopy.joinSending : "Asking your server…") }
        case .waiting:
            FormSection { FormStatus(.working, "Waiting for approval. On the device that showed the code, choose Approve.") }
        case .joined:
            FormSection {
                FormStatus(.ok, wording.isHosted
                    ? PlainpostSyncCopy.joinConnected(platform: PlainpostSyncCopy.thisPlatform)
                    : "This \(NodeAccountCopy.thisDevice) is connected to your server.")
            }
        }
    }

    @ViewBuilder
    private var entry: some View {
        // How the link gets here is the footer; a failure's words name the Sync Node, so Plainpost Sync says it in its own.
        FormSection(footer: wording.isHosted ? PlainpostSyncCopy.joinPasteGuidance(platform: PlainpostSyncCopy.thisPlatform) : Self.pasteGuidance) {
            if case .failed(let message) = model.join {
                NodeAccountMessageRow(message: wording.isHosted ? PlainpostSyncCopy.joinFailed : message)
            }
            #if os(iOS) && canImport(VisionKit)
            if NodeJoinCodeScanner.isAvailable {
                FormButton("Scan Code", role: .primary, systemImage: "qrcode.viewfinder", identifier: "sync-node.join.scan") {
                    isScanning = true
                }
            }
            #endif
            FormTextField("Code", text: $text, prompt: "plainpost-join:…", kind: .url, lines: 2 ... 4, focus: $codeFocused,
                          identifier: "sync-node.join.code", onSubmit: submitCode)
        }
    }

    private var trimmedCode: String { text.trimmingCharacters(in: .whitespacesAndNewlines) }

    private func submitCode() {
        guard !trimmedCode.isEmpty else { return }
        Task { await model.join(code: text) }
    }

    /// Cancel while nothing is sent yet; Close once the other device has the request; none once joined.
    private var cancel: FormSheetAction? {
        switch model.join {
        case .idle, .failed, .confirming: .cancel(identifier: "sync-node.join.cancel") { model.dismissJoin() }
        case .sending: .cancel(isEnabled: false, identifier: "sync-node.join.cancel") {}
        case .waiting: .cancel("Close", identifier: "sync-node.join.cancel") { model.dismissJoin() }
        case .joined: nil
        }
    }

    private var confirm: FormSheetAction? {
        switch model.join {
        case .idle, .failed:
            FormSheetAction("Join", isEnabled: !trimmedCode.isEmpty, identifier: "sync-node.join.submit", action: submitCode)
        case .confirming(let link):
            FormSheetAction("Join", identifier: "sync-node.join.submit") { Task { await model.join(code: link) } }
        case .sending:
            FormSheetAction("Join", isWorking: true, identifier: "sync-node.join.submit") {}
        case .waiting:
            nil
        case .joined:
            FormSheetAction("Done", identifier: "sync-node.join.done") { model.dismissJoin() }
        }
    }

    private func confirmation(link: String, replacesEnded: Bool) -> [String] {
        switch wording {
        case .selfHost: NodeAccountCopy.joinConfirmation(host: NodeAccountPageModel.host(ofCode: link), replacesEnded: replacesEnded)
        case .hosted: PlainpostSyncCopy.joinConfirmation(platform: PlainpostSyncCopy.thisPlatform, replacesEnded: replacesEnded)
        }
    }

    /// The Mac doesn't scan: the link comes by AirDrop (it opens here) or a paste.
    static var pasteGuidance: String {
        #if os(macOS)
        "On your other device, choose Add a Device on its Sync settings page, then AirDrop the link to \(OnboardingCopy.thisDevice) or paste it here."
        #else
        "Or paste the link from your other device’s Add a Device."
        #endif
    }
}

#if os(iOS) && canImport(VisionKit)
/// The camera scanner for a join QR code (VisionKit). It reports the first
/// `plainpost-join:` code it sees.
struct NodeJoinCodeScanner: UIViewControllerRepresentable {
    let found: @MainActor (String) -> Void

    @MainActor
    static var isAvailable: Bool { DataScannerViewController.isSupported && DataScannerViewController.isAvailable }

    func makeUIViewController(context: Context) -> DataScannerViewController {
        let scanner = DataScannerViewController(
            recognizedDataTypes: [.barcode(symbologies: [.qr])],
            qualityLevel: .balanced,
            recognizesMultipleItems: false,
            isHighFrameRateTrackingEnabled: false,
            isHighlightingEnabled: true
        )
        scanner.delegate = context.coordinator
        try? scanner.startScanning()
        return scanner
    }

    func updateUIViewController(_ controller: DataScannerViewController, context: Context) {}

    static func dismantleUIViewController(_ controller: DataScannerViewController, coordinator: Coordinator) {
        controller.stopScanning()
    }

    func makeCoordinator() -> Coordinator { Coordinator(found: found) }

    final class Coordinator: NSObject, DataScannerViewControllerDelegate {
        let found: @MainActor (String) -> Void
        private var reported = false

        init(found: @escaping @MainActor (String) -> Void) { self.found = found }

        func dataScanner(_ dataScanner: DataScannerViewController, didAdd addedItems: [RecognizedItem], allItems: [RecognizedItem]) {
            for item in addedItems {
                guard !reported, case .barcode(let barcode) = item, let value = barcode.payloadStringValue,
                      value.hasPrefix("plainpost-join:") else { continue }
                reported = true
                dataScanner.stopScanning()
                MainActor.assumeIsolated { found(value) }
            }
        }
    }
}
#endif

// MARK: Flows

extension View {
    /// The Node-account sheets and the Set Up file picker, for any surface that starts them
    /// (the Sync Node page, its entry section, the window a shared link opens in).
    func nodeAccountFlows(_ model: NodeAccountPageModel) -> some View {
        modifier(NodeAccountFlows(model: model))
    }
}

private struct NodeAccountFlows: ViewModifier {
    @ObservedObject var model: NodeAccountPageModel

    private var showsAddDevice: Binding<Bool> {
        Binding(get: {
            model.addDevice != .idle && !(model.showsAddDeviceCodeInline && model.addDevice.isCodeStage)
        }, set: { if !$0, !(model.showsAddDeviceCodeInline && model.addDevice.isCodeStage) { model.cancelAddDevice() } })
    }

    private var showsJoin: Binding<Bool> {
        Binding(get: { model.isJoinPresented }, set: { if !$0 { model.dismissJoin() } })
    }

    private var showsServerAdditions: Binding<Bool> {
        Binding(get: { model.serverAdditionsChoice != nil }, set: { if !$0 { model.serverAdditionsChoice = nil } })
    }

    func body(content: Content) -> some View {
        content
            .sheet(isPresented: showsJoin) { NodeAccountJoinSheet(model: model) }
            .sheet(isPresented: showsAddDevice) { NodeAccountAddDeviceSheet(model: model) }
            .fileImporter(
                isPresented: $model.isSetUpImporterPresented,
                allowedContentTypes: [.plainpostServerSetup],
                allowsMultipleSelection: false,
                onCompletion: model.completeSetUpImport
            )
            // A Server Setup file, from the entry points or Set Up Again.
            .confirmationDialog(NodeAccountCopy.serverAdditionsTitle, isPresented: showsServerAdditions, titleVisibility: .visible) {
                Button(NodeAccountCopy.serverAdditionsNo) { model.answerServerAdditions(allow: false) }
                    .accessibilityIdentifier("sync-node.entry.server-additions.no")
                Button(NodeAccountCopy.serverAdditionsYes) { model.answerServerAdditions(allow: true) }
                    .accessibilityIdentifier("sync-node.entry.server-additions.yes")
            } message: { Text(NodeAccountCopy.serverAdditionsMessage) }
            .confirmationDialog(NodeAccountCopy.stopUsingTitle, isPresented: $model.isStopUsingConfirmationPresented, titleVisibility: .visible) {
                Button(NodeAccountCopy.stopUsingConfirm, role: .destructive) { Task { await model.stopUsingServer() } }
                    .accessibilityIdentifier("sync-node.node-account.stop-using-confirm")
                Button("Cancel", role: .cancel) {}
            } message: { Text(NodeAccountCopy.stopUsingMessage) }
            // Reconnect, when the stored session is gone too: the server's address.
            .alert(NodeAccountCopy.reconnectAddressTitle, isPresented: $model.isReconnectAddressPresented) {
                TextField(NodeAccountCopy.reconnectAddressPlaceholder, text: $model.reconnectAddress)
                    .autocorrectionDisabled()
                    #if os(iOS)
                    .textInputAutocapitalization(.never)
                    .keyboardType(.URL)
                    #endif
                    .accessibilityIdentifier("sync-node.reconnect.address")
                Button(NodeAccountCopy.reconnectContinue) { Task { await model.submitReconnectAddress() } }
                    .accessibilityIdentifier("sync-node.reconnect.address-continue")
                Button("Cancel", role: .cancel) {}
            } message: { Text(NodeAccountCopy.reconnectAddressMessage(device: NodeAccountCopy.thisDevice)) }
            // Reconnect, when more than one saved server fits: the person picks.
            .confirmationDialog(NodeAccountCopy.reconnectChooseTitle, isPresented: $model.isReconnectPickerPresented, titleVisibility: .visible) {
                ForEach(model.reconnectChoices) { choice in
                    Button(NodeAccountCopy.reconnectChoice(choice)) { Task { await model.pickReconnect(choice) } }
                        .accessibilityIdentifier("sync-node.reconnect.choice.\(choice.accountID)")
                }
                Button("Cancel", role: .cancel) {}
            }
            // The system's alert with a text field: Erase waits for the exact phrase.
            .alert(NodeAccountCopy.eraseTitle, isPresented: $model.isEraseConfirmationPresented) {
                TextField(NodeAccountCopy.eraseConfirmation, text: $model.eraseConfirmationText)
                    .autocorrectionDisabled()
                    #if os(iOS)
                    .textInputAutocapitalization(.characters)
                    #endif
                    .accessibilityIdentifier("sync-node.node-account.erase-confirmation")
                Button("Cancel", role: .cancel) {}
                Button("Erase", role: .destructive) {
                    let typed = model.eraseConfirmationText
                    Task { await model.erase(confirmation: typed) }
                }
                .disabled(model.eraseConfirmationText != NodeAccountCopy.eraseConfirmation)
                .accessibilityIdentifier("sync-node.node-account.erase-confirm")
            } message: {
                Text(NodeAccountCopy.eraseMessage)
            }
    }
}

public extension View {
    /// Shows the Join with a Code sheet when a `plainpost-join:` link opens the app, over
    /// whatever window it opened in.
    func nodeAccountJoinLinks(_ model: NodeAccountPageModel?) -> some View {
        modifier(NodeAccountJoinLinks(model: model))
    }
}

private struct NodeAccountJoinLinks: ViewModifier {
    let model: NodeAccountPageModel?

    func body(content: Content) -> some View {
        if let model {
            content.modifier(NodeAccountJoinLinkSheet(model: model))
        } else {
            content
        }
    }
}

private struct NodeAccountJoinLinkSheet: ViewModifier {
    @ObservedObject var model: NodeAccountPageModel
    @State private var id = UUID()

    func body(content: Content) -> some View {
        content
            // One presenter at a time: the newest that appeared (a Settings sheet over the
            // iPhone's mail, the Mac's newest window), so the sheet always has a place to show.
            .onAppear { model.registerLinkPresenter(id) }
            .onDisappear { model.unregisterLinkPresenter(id) }
            .sheet(isPresented: Binding(
                get: { model.isLinkJoinPresented && model.linkPresenters.last == id },
                set: { if !$0 { model.dismissJoin() } }
            )) {
                NodeAccountJoinSheet(model: model)
            }
    }
}

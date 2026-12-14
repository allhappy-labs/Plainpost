import PlainpostAccountProtocol
import PlainpostCore
import PlainpostServiceIPC
import SwiftUI

/// Turning on Plainpost Sync (spec §6.1): one navigation stack in a sheet, from the explainer to
/// Ready. The model comes from `\.plainpostSettingsHost.plainpostSync`; without one it shows nothing.
///
/// Contract for entry points (the redesign's Phase 3 included):
/// - Preferred: call `model.present(.needsSyncSheet(feature))` (or `.onboarding`, `.settings`). The
///   presentation hook (`plainpostSyncTurnOn(_:)`, already on both root views) shows this view in
///   its one sheet, so a resume at launch never stacks a second flow.
/// - Also supported: present `PlainpostSyncTurnOnFlow(entry:)` in the host's own sheet. On appear it
///   applies the same gate and first step as `present(_:)` (an entry that isn't offered closes the
///   host's sheet at once), a resume doesn't open the hook's sheet while it shows, and Not now and
///   Done close the host's sheet through `@Environment(\.dismiss)`.
// STABLE API (Global Constraints): the redesign's Phase 3 presents PlainpostSyncTurnOnFlow(entry: .needsSyncSheet(feature));
// the init stays as is in P1.
public struct PlainpostSyncTurnOnFlow: View {
    @Environment(\.plainpostSettingsHost) private var host
    @Environment(\.plainpostSyncPresentedByHook) private var presentedByHook
    @Environment(\.dismiss) private var dismissSheet
    private let entry: PlainpostSyncTurnOnEntry

    public init(entry: PlainpostSyncTurnOnEntry) {
        self.entry = entry
    }

    public var body: some View {
        if let model = host.plainpostSync {
            if presentedByHook {
                PlainpostSyncFlowContent(model: model) { model.dismiss() }
            } else {
                PlainpostSyncFlowContent(model: model) {
                    model.dismiss()
                    dismissSheet()
                }
                .onAppear {
                    if !model.beginExternal(entry) { dismissSheet() }
                }
                .onDisappear { model.endExternal() }
            }
        }
    }
}

private struct PlainpostSyncPresentedByHookKey: EnvironmentKey {
    static let defaultValue = false
}

extension EnvironmentValues {
    /// True inside the hook's own sheet (`plainpostSyncTurnOn(_:)`).
    var plainpostSyncPresentedByHook: Bool {
        get { self[PlainpostSyncPresentedByHookKey.self] }
        set { self[PlainpostSyncPresentedByHookKey.self] = newValue }
    }
}

/// The flow's sheet: the current step's screen, iPhone full height, Mac 460 pt wide.
struct PlainpostSyncFlowContent: View {
    @ObservedObject var model: PlainpostSyncModel
    /// Not now and Done: the model's dismissal, and the host's sheet when it owns this one.
    let close: @MainActor () -> Void

    var body: some View {
        NavigationStack {
            PlainpostSyncStepView(model: model, step: model.step, close: close)
                .toolbar {
                    if Self.hasOwnClose(model.step) == false {
                        ToolbarItem(placement: .cancellationAction) {
                            Button(PlainpostSyncCopy.notNow, action: close)
                                .accessibilityIdentifier("plainpost-sync.close")
                        }
                    }
                }
        }
        #if os(macOS)
        .frame(width: 460)
        .frame(minHeight: 420)
        #else
        .presentationDetents([.large])
        #endif
    }

    /// Screens whose own buttons close the flow (Not now, Done).
    static func hasOwnClose(_ step: PlainpostSyncStep) -> Bool {
        switch step {
        case .intro, .failed, .finishSetUp, .ready, .startOverScheduled, .paused, .warningEmail, .recoveryKey: true
        case .working, .signIn, .invite, .secondDevice, .search, .accounts, .erasing, .subscribe: false
        }
    }
}

/// One step's screen, with the progress card above every screen after the explainer.
struct PlainpostSyncStepView: View {
    @ObservedObject var model: PlainpostSyncModel
    let step: PlainpostSyncStep
    var close: (@MainActor () -> Void)?
    /// Kept here, not in the invite screen, so a refused code stays in the field to correct.
    @State private var inviteCode = ""

    private func closeFlow() {
        if let close { close() } else { model.dismiss() }
    }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.l + PlainpostTokens.Spacing.xxs) {
                if case .intro = step {
                    // Turning on links this device with Plainpost, which needs a current account bootstrap manifest (#87).
                    BootstrapManifestUpdateNotice()
                } else {
                    PlainpostSyncProgressCard(stage: model.stage)
                }
                screen
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
            .padding(PlainpostTokens.Spacing.xl)
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("plainpost-sync.\(Self.screenName(step))")
        }
        .refreshesBootstrapManifestUpdate()
    }

    static func screenName(_ step: PlainpostSyncStep) -> String {
        switch step {
        case .intro: "intro"
        case .working: "working"
        case .signIn: "sign-in"
        case .invite: "invite"
        case .secondDevice: "second-device"
        case .search: "search"
        case .warningEmail: "warning-email"
        case .recoveryKey: "recovery-key"
        case .accounts: "accounts"
        case .ready: "ready"
        case .failed: "failed"
        case .erasing: "erasing"
        case .startOverScheduled: "start-over-scheduled"
        case .paused: "paused"
        case .finishSetUp: "finish-set-up"
        case .subscribe: "subscribe"
        }
    }

    private var platform: PlainpostSyncCopy.Platform {
        model.dependencies.platform == .macos ? .mac : .iPhone
    }

    @ViewBuilder
    private var screen: some View {
        switch step {
        case .intro(let notice):
            PlainpostSyncIntroScreen(model: model, notice: notice, close: closeFlow)
        case .working:
            EmptyView()
        case .signIn:
            // The flow's Not now closes it (and cancels the sign-in), so the sheet shows no close of its own.
            if let sheet = model.signInSheet { HostedSignInView(model: sheet, showsClose: false) }
        case .invite(let message):
            PlainpostSyncInviteScreen(model: model, message: message, code: $inviteCode)
        case .secondDevice:
            PlainpostSyncSecondDeviceScreen(model: model, platform: platform)
        case .search:
            PlainpostSyncSearchScreen(model: model)
        case .warningEmail:
            PlainpostSyncWarningEmailScreen(sync: model)
        case .recoveryKey:
            PlainpostSyncRecoveryKeyScreen(model: model.page.recoveryKey, hosted: true) { model.recoveryKeyStepDone() }
        case .accounts:
            if let checklist = model.checklist {
                PlainpostSyncChecklistView(checklist: checklist, platform: platform) { model.finishAccounts() }
            }
        case .ready:
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
                SheetHeader(title: PlainpostSyncCopy.ready)
                LoadingRow(PlainpostSyncCopy.syncingMail)
                Text(model.page.state?.hasRecoveryKey == true ? PlainpostSyncCopy.recoveryKeySavedReassurance : PlainpostSyncCopy.recoveryBeta).font(PlainpostTokens.Typography.callout).foregroundStyle(.secondary)
                PlainpostSyncDoneButton(close: closeFlow)
            }
        case .failed(let message, let retry):
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
                Text(message).font(PlainpostTokens.Typography.headline)
                // One slot, so stacked they keep their order (Try Again first).
                ActionButtonRow(spreads: false) {
                    EmptyView()
                } primary: {
                    Button(PlainpostSyncCopy.tryAgain) { Task { await model.retry() } }
                        .buttonStyle(.plainpost(.primary))
                        .accessibilityIdentifier("plainpost-sync.failed.try-again")
                    Button(PlainpostSyncCopy.notNow, action: closeFlow)
                        .buttonStyle(.plainpost(.secondary))
                        .accessibilityIdentifier("plainpost-sync.failed.not-now")
                }
                if retry == .genesis, model.startOverAvailable {
                    PlainpostSyncStartOverOffer(model: model)
                }
            }
        case .finishSetUp:
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
                Text(PlainpostSyncCopy.finishSettingUp).font(PlainpostTokens.Typography.headline)
                ActionButtonRow(spreads: false) {
                    EmptyView()
                } primary: {
                    Button(PlainpostSyncCopy.continueButton) { Task { await model.continueSetUp() } }
                        .buttonStyle(.plainpost(.primary))
                        .accessibilityIdentifier("plainpost-sync.finish-set-up.continue")
                    Button(PlainpostSyncCopy.notNow, action: closeFlow)
                        .buttonStyle(.plainpost(.secondary))
                        .accessibilityIdentifier("plainpost-sync.finish-set-up.not-now")
                }
            }
        case .erasing:
            LoadingRow(PlainpostSyncCopy.eraseFinishing)
        case .startOverScheduled(let erasesAt):
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
                Text(PlainpostSyncCopy.startOverScheduled(erasesAt: erasesAt))
                Text(PlainpostSyncCopy.turnOnAgain(platform: platform)).foregroundStyle(.secondary)
                PlainpostSyncDoneButton(close: closeFlow)
            }
        case .subscribe:
            PlainpostSyncSubscribeStep(model: model)
        case .paused(let erasesAt):
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
                Text(PlainpostSyncCopy.paused).font(PlainpostTokens.Typography.headline)
                Text(PlainpostSyncCopy.pausedDetail(erasesAt: erasesAt)).foregroundStyle(.secondary)
                PlainpostSyncBillingActionRow(model: model, action: model.renewAction, label: PlainpostSyncCopy.renew, identifier: "plainpost-sync.paused.renew")
                PlainpostSyncDoneButton(close: closeFlow)
            }
        }
    }
}

private struct PlainpostSyncDoneButton: View {
    let close: @MainActor () -> Void

    var body: some View {
        HStack {
            Spacer()
            Button(PlainpostSyncCopy.done, action: close)
                .buttonStyle(.plainpost(.primary))
                .keyboardShortcut(.defaultAction)
                .accessibilityIdentifier("plainpost-sync.done")
        }
    }
}

private struct PlainpostSyncIntroScreen: View {
    let model: PlainpostSyncModel
    let notice: String?
    let close: @MainActor () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs) {
            SheetHeader(title: PlainpostSyncCopy.turnOn)
            Text(PlainpostSyncCopy.explainer)
            Link(PlainpostSyncCopy.privacyLink, destination: PlainpostSyncCopy.privacyURL)
                .accessibilityIdentifier("plainpost-sync.intro.privacy")
            if let notice {
                Text(notice).foregroundStyle(.secondary)
                    .accessibilityIdentifier("plainpost-sync.intro.notice")
            }
            ActionButtonRow {
                Button(PlainpostSyncCopy.notNow, action: close)
                    .buttonStyle(.plainpost(.secondary))
                    .accessibilityIdentifier("plainpost-sync.intro.not-now")
            } primary: {
                Button(PlainpostSyncCopy.turnOn) { Task { await model.turnOn() } }
                    .buttonStyle(.plainpost(.primary))
                    .accessibilityIdentifier("plainpost-sync.intro.turn-on")
            }
        }
    }
}

private struct PlainpostSyncInviteScreen: View {
    let model: PlainpostSyncModel
    let message: String?
    @Binding var code: String
    @FocusState private var codeFocused: Bool

    private var trimmed: String { code.trimmingCharacters(in: .whitespacesAndNewlines) }

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            SheetHeader(title: PlainpostSyncCopy.inviteTitle)
            PlainpostTextField(PlainpostSyncCopy.inviteTitle, text: $code, focus: $codeFocused,
                               identifier: "plainpost-sync.invite.code", onSubmit: submit)
                .autocorrectionDisabled()
                #if os(iOS)
                .textInputAutocapitalization(.characters)
                #endif
            if let message {
                StatusMessage(.error, message)
                    .accessibilityIdentifier("plainpost-sync.invite.message")
            }
            HStack {
                Spacer(minLength: 0)
                FormPrimaryAction(PlainpostSyncCopy.continueButton, identifier: "plainpost-sync.invite.continue", action: submit)
                    .disabled(trimmed.isEmpty)
            }
        }
    }

    private func submit() {
        let value = trimmed
        guard !value.isEmpty else { return }
        Task { await model.submitInvite(value) }
    }
}

private struct PlainpostSyncSecondDeviceScreen: View {
    @ObservedObject var model: PlainpostSyncModel
    @ObservedObject var page: NodeAccountPageModel
    let platform: PlainpostSyncCopy.Platform

    init(model: PlainpostSyncModel, platform: PlainpostSyncCopy.Platform) {
        self.model = model
        page = model.page
        self.platform = platform
    }

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs) {
            Text(PlainpostSyncCopy.alreadyOn(platform: platform))
            Button(PlainpostSyncCopy.joinWithCode) { model.joinWithCode() }
                .buttonStyle(.plainpost(.primary))
                .accessibilityIdentifier("plainpost-sync.second-device.join")
            Button(PlainpostSyncCopy.useRecoveryKey) { model.useRecoveryKey() }
                .buttonStyle(.plainpost(.secondary))
                .accessibilityIdentifier("plainpost-sync.second-device.recovery-key")
            Text(PlainpostSyncCopy.recoveryBeta).font(PlainpostTokens.Typography.callout).foregroundStyle(.secondary)
            if model.startOverAvailable {
                PlainpostSyncStartOverOffer(model: model)
            } else if let message = model.startOverMessage {
                StatusMessage(.error, message)
            }
        }
        .sheet(isPresented: Binding(get: { page.isJoinPresented }, set: { if !$0 { page.dismissJoin() } })) {
            NodeAccountJoinSheet(model: page, wording: .hosted)
        }
        .sheet(isPresented: Binding(get: { page.isUseRecoveryKeyPresented }, set: { page.isUseRecoveryKeyPresented = $0 })) {
            PlainpostSyncUseRecoveryKeySheet(model: page.useRecoveryKey, hosted: true) {
                page.isUseRecoveryKeyPresented = false
                Task { await model.recoveredDevice() }
            }
        }
    }
}

/// "Don’t have your other devices?": Start Over, after a confirmation.
private struct PlainpostSyncStartOverOffer: View {
    @ObservedObject var model: PlainpostSyncModel
    @State private var confirming = false

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            Divider()
            Text(PlainpostSyncCopy.startOverOffer).font(PlainpostTokens.Typography.callout)
            Button(PlainpostSyncCopy.startOverButton, role: .destructive) { confirming = true }
                .buttonStyle(.plainpost(.destructive))
                .accessibilityIdentifier("plainpost-sync.start-over")
            if let message = model.startOverMessage {
                StatusMessage(.error, message)
                    .accessibilityIdentifier("plainpost-sync.start-over.message")
            }
        }
        .confirmationDialog(PlainpostSyncCopy.startOverTitle, isPresented: $confirming, titleVisibility: .visible) {
            Button(PlainpostSyncCopy.startOverButton, role: .destructive) { Task { await model.startOver() } }
        } message: {
            Text(PlainpostSyncCopy.startOverMessage)
        }
    }
}

private struct PlainpostSyncSearchScreen: View {
    let model: PlainpostSyncModel
    @State private var insideMessages = false

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            SheetHeader(title: PlainpostSyncCopy.searchTitle)
            Text(PlainpostSyncCopy.searchDefault)
            Text(PlainpostSyncCopy.searchOn).foregroundStyle(.secondary)
            Text(PlainpostSyncCopy.searchOff).foregroundStyle(.secondary)
            FormToggle(PlainpostSyncCopy.searchTitle, isOn: $insideMessages, identifier: "plainpost-sync.search.toggle")
            Text(PlainpostSyncCopy.searchLater).font(PlainpostTokens.Typography.caption).foregroundStyle(.secondary)
            ActionButtonRow {
                Button(PlainpostSyncCopy.skip) { model.skipSearch() }
                    .buttonStyle(.plainpost(.secondary))
                    .accessibilityIdentifier("plainpost-sync.search.skip")
            } primary: {
                Button(PlainpostSyncCopy.continueButton) {
                    let answer = insideMessages
                    Task { await model.answerSearch(insideMessages: answer) }
                }
                .buttonStyle(.plainpost(.primary))
                .accessibilityIdentifier("plainpost-sync.search.continue")
            }
        }
    }
}

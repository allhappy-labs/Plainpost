import PlainpostAccounts
import PlainpostAI
import SwiftUI

/// The onboarding pages, full-window in place of the mail shell: Welcome, then Add your email
/// through Your iPhone and this Mac with Back, Skip and the step dots. After onboarding, a Mac
/// with no accounts left shows the Add your email page alone.
struct OnboardingView: View {
    @ObservedObject var model: OnboardingModel
    /// Owned here, so the accounts added on Add your email outlive the page.
    @StateObject private var emailSetup: EmailFirstSetupModel
    private let accountSetup: AccountSetupViewModel
    private let nodeAccountPage: NodeAccountPageModel?
    private let splits: InboxSplitsModel
    private let aiSettings: AIProviderSettingsViewModel
    private let aiServices: OnboardingAIModel.Services?
    private let notificationPermission: NotificationPermissionModel
    private let makeGetMeToZero: (() -> GetMeToZeroModel?)?
    private let firstSyncFinished: (() async -> Bool)?
    /// DEBUG: takes Add your email to a state (`OnboardingSetupPreview`).
    private let debugSetupDriver: (@MainActor (EmailFirstSetupModel) async -> Void)?

    static let contentWidth = OnboardingLayout.contentWidth
    private static let headerHeight: CGFloat = 52
    /// The page has scrolled under the header.
    @State private var contentScrolled = false

    init(
        model: OnboardingModel,
        accountSetup: AccountSetupViewModel,
        nodeAccountPage: NodeAccountPageModel?,
        aiSettings: AIProviderSettingsViewModel,
        aiServices: OnboardingAIModel.Services?,
        splits: InboxSplitsModel,
        notificationPermission: NotificationPermissionModel,
        makeGetMeToZero: (() -> GetMeToZeroModel?)? = nil,
        firstSyncFinished: (() async -> Bool)? = nil,
        detector: @autoclosure @escaping () -> any ProviderDetecting = ProcessProviderDetector(),
        debugSetupDriver: (@MainActor (EmailFirstSetupModel) async -> Void)? = nil
    ) {
        self.debugSetupDriver = debugSetupDriver
        self.model = model
        self.accountSetup = accountSetup
        self.nodeAccountPage = nodeAccountPage
        self.splits = splits
        self.aiSettings = aiSettings
        self.aiServices = aiServices
        self.notificationPermission = notificationPermission
        self.makeGetMeToZero = makeGetMeToZero
        self.firstSyncFinished = firstSyncFinished
        _emailSetup = StateObject(wrappedValue: {
            let setup = EmailFirstSetupModel(setup: accountSetup, detector: detector())
            // Kept app-wide, so the AI step in any window renames them.
            setup.onAccountAdded = { [weak model] in model?.accountAdded($0) }
            return setup
        }())
    }

    var body: some View {
        Group {
            if model.showsAddEmailOnly {
                addEmail
                    .accessibilityElement(children: .contain)
                    .accessibilityIdentifier("onboarding.page.addEmail")
            } else if let step = model.step {
                if step == .welcome {
                    OnboardingWelcomePage(start: model.advance)
                } else {
                    page(step)
                }
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(PlainpostTokens.Palette.windowBackground)
        .modifier(JoinFlows(page: nodeAccountPage, joined: model.joinedWithCode))
        // Adding the first account replaced the runtime under the page: it stays, on the new one.
        .onChange(of: ObjectIdentifier(accountSetup)) { _, _ in emailSetup.adopt(accountSetup) }
        .task {
            guard let debugSetupDriver else { return }
            await debugSetupDriver(emailSetup)
        }
    }

    private func page(_ step: OnboardingStep) -> some View {
        VStack(spacing: 0) {
            header(step)
            content(step)
                .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .top)
        }
        .environment(\.onboardingScrolled, $contentScrolled)
        .onChange(of: step) { _, _ in contentScrolled = false }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("onboarding.page.\(step.rawValue)")
    }

    /// The one bar over every page: Back, the step dots and Skip. It is opaque, and draws a
    /// hairline once the page scrolls under it.
    private func header(_ step: OnboardingStep) -> some View {
        HStack(spacing: PlainpostTokens.Spacing.s) {
            // Each side keeps its half of the bar even when empty, so the dots stay centred.
            ZStack(alignment: .leading) {
                Color.clear.frame(height: 1)
                // A hidden Back keeps the bar's height when there is none (the ready step).
                Button(action: {}) { Label(OnboardingCopy.back, systemImage: "chevron.left") }
                    .buttonStyle(.plainpost(.quiet))
                    .hidden()
                    .accessibilityHidden(true)
                if let back = backAction(step) {
                    Button(action: back) {
                        // The accent, as a navigation bar's Back: grey reads as disabled.
                        Label(OnboardingCopy.back, systemImage: "chevron.left")
                            .foregroundStyle(PlainpostTokens.Palette.accent)
                    }
                    .buttonStyle(.plainpost(.quiet))
                    .disabled(!emailSetup.canUseDifferentEmail && step == .addEmail)
                    .keyboardShortcut(backTakesEscape(step) ? .cancelAction : nil)
                    .accessibilityIdentifier("onboarding.back")
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            if showsSetupProgress(step) {
                OnboardingStepDots(current: step, steps: model.steps.filter { $0.isPage && $0 != .welcome })
                    .fixedSize()
            }
            ZStack(alignment: .trailing) {
                Color.clear.frame(height: 1)
                // Get Me To Zero has its own ways out; Sync's Not now (or Continue) is its Skip.
                if step.isSkippable, step != .getMeToZero, step != .sync {
                    Button(action: model.skip) {
                        Text(OnboardingCopy.skip).foregroundStyle(PlainpostTokens.Palette.accent)
                    }
                    .buttonStyle(.plainpost(.quiet))
                    .accessibilityIdentifier("onboarding.skip")
                }
            }
            .frame(maxWidth: .infinity, alignment: .trailing)
        }
        .padding(.horizontal, PlainpostTokens.Spacing.l)
        .padding(.vertical, PlainpostTokens.Spacing.s)
        // geometry: the bar keeps its height with neither button; it grows with large text
        .frame(minHeight: Self.headerHeight)
        .background(PlainpostTokens.Palette.windowBackground)
        .overlay(alignment: .bottom) {
            Divider().opacity(contentScrolled ? 1 : 0)
        }
        .animation(.easeOut(duration: 0.15), value: contentScrolled)
    }

    /// Back goes up one level: a provider's step to the provider list, the list to Welcome.
    /// None once an account is ready (Continue and Add Another Account lead on), at the end of
    /// the cover, or in a replayed tour.
    private func backAction(_ step: OnboardingStep) -> (() -> Void)? {
        guard showsSetupProgress(step) else { return nil }
        if step == .addEmail {
            if isConnected { return nil }
            if emailSetup.provider != nil { return { [emailSetup] in emailSetup.showAllProviders() } }
        }
        return model.back
    }

    /// Escape leaves a provider's address step, as the provider list's own Back did.
    private func backTakesEscape(_ step: OnboardingStep) -> Bool {
        step == .addEmail && emailSetup.provider != nil && emailSetup.phase == .enterEmail
    }

    private func showsSetupProgress(_ step: OnboardingStep) -> Bool { step.isPage && !model.isReplaying }

    @ViewBuilder
    private func content(_ step: OnboardingStep) -> some View {
        switch step {
        case .addEmail:
            addEmail
        case .ai:
            let ai = aiModel
            OnboardingAIPage(model: ai, onContinue: { confirm(ai) })
        case .splits:
            OnboardingSplitsPage(
                splits: splits,
                aiIsOff: aiSettings.selectedProviderID == AIProviderSelection.offProviderID,
                advance: model.advance
            )
        case .sync:
            OnboardingSyncStep(page: nodeAccountPage, advance: model.advance)
        case .devices:
            OnboardingDevicesPage(
                splits: splits,
                permission: notificationPermission,
                nodeAccountPage: nodeAccountPage,
                defaultMailApp: DefaultMailApp.current,
                advance: model.advance
            )
        #if os(iOS)
        case .swipeTutorial:
            MobileSwipeTutorial(aiIsOff: aiSettings.selectedProviderID == AIProviderSelection.offProviderID, finish: model.advance)
        case .defaultMailApp:
            MobileDefaultMailAppPage(advance: model.advance)
        case .getMeToZero:
            MobileOnboardingGetMeToZero(make: { makeGetMeToZero?() }, firstSyncFinished: { await firstSyncFinished?() ?? true }, finish: model.getMeToZeroDismissed)
        case .welcome, .tutorial:
            EmptyView()
        #else
        case .welcome, .tutorial, .swipeTutorial, .defaultMailApp, .getMeToZero:
            // Welcome has its own page; the tour runs over the mail.
            EmptyView()
        #endif
        }
    }

    private var addEmail: some View {
        EmailFirstSetupView(
                model: emailSetup,
                onContinue: model.advance,
                continueEnabled: !model.isRuntimeSwapPending,
                onJoinWithCode: nodeAccountPage.map { page in { page.presentJoin() } },
                // The onboarding header's Back leads back to the provider list; the Add your
                // email page alone (no header) keeps the setup's own.
                showsProviderBack: model.showsAddEmailOnly
        )
        // An account from before (a relaunch, Back) can continue without adding another: a bar
        // under the setup's scroll view, so the setup scrolls under it rather than into it.
        .safeAreaBar(edge: .bottom, spacing: 0) {
            if model.accountsExist, !isConnected {
                Button(OnboardingCopy.continueWithAccounts, action: model.advance)
                    .buttonStyle(.plainpost(.link, size: .inline))
                    .multilineTextAlignment(.center)
                    .disabled(model.isRuntimeSwapPending)
                    // Inside the page's margins, wrapping at large text.
                    .onboardingColumnPadding()
                    .padding(.vertical, PlainpostTokens.Spacing.s)
                    .frame(maxWidth: .infinity)
                    .accessibilityIdentifier("onboarding.addEmail.continue")
            }
        }
    }

    /// The app's one AI step, so a page moved to another window keeps what was typed.
    private var aiModel: OnboardingAIModel {
        model.aiModel { OnboardingAIModel(settings: aiSettings, services: aiServices ?? .unavailable) }
    }

    /// Saves the choice and profile; the name typed renames the accounts added on Add your email.
    private func confirm(_ ai: OnboardingAIModel) {
        let setup = emailSetup.setup
        if ai.confirm(addedAccountIDs: model.addedAccountIDs, renameAccount: { name, accountID in
            Task { await setup.saveDisplayName(name, accountID: accountID) }
        }) {
            model.advance()
        }
    }

    private var isConnected: Bool {
        if case .connected = emailSetup.phase { return true }
        return false
    }
}

/// Join with a code: the existing Sync Node join sheet. A finished join continues onboarding.
private struct JoinFlows: ViewModifier {
    let page: NodeAccountPageModel?
    let joined: () -> Void

    func body(content: Content) -> some View {
        if let page {
            content.modifier(JoinObserver(page: page, joined: joined)).nodeAccountFlows(page)
        } else {
            content
        }
    }
}

private struct JoinObserver: ViewModifier {
    @ObservedObject var page: NodeAccountPageModel
    let joined: () -> Void

    func body(content: Content) -> some View {
        content.onChange(of: page.join) { _, flow in
            if flow == .joined { joined() }
        }
    }
}

/// The Sync step over this device's Sync page model: Turn on Plainpost Sync where this build
/// offers it, Use my own server and Not now.
private struct OnboardingSyncStep: View {
    let page: NodeAccountPageModel?
    let advance: @MainActor () -> Void

    var body: some View {
        if let page {
            Observed(page: page, advance: advance)
        } else {
            OnboardingSyncPage(
                hooks: OnboardingSyncHooks(hasMembership: { false }, turnOn: nil, useOwnServer: {}, joinWithCode: {}),
                setUpFailure: nil, isMember: false, advance: advance
            )
        }
    }

    private struct Observed: View {
        @ObservedObject var page: NodeAccountPageModel
        let advance: @MainActor () -> Void
        @Environment(\.plainpostSettingsHost) private var host

        var body: some View {
            OnboardingSyncPage(
                hooks: OnboardingSyncHooks(
                    hasMembership: { [page] in page.isNodeAccount },
                    turnOn: OnboardingSyncHooks.turnOnHook(sync: host.plainpostSync),
                    useOwnServer: { [page] in page.presentSetUpImporter() },
                    joinWithCode: { [page] in page.presentJoin() }
                ),
                setUpFailure: setUpFailure,
                isMember: page.isNodeAccount,
                advance: advance
            )
        }

        private var setUpFailure: String? {
            if case .failed(let message) = page.setUp { return message }
            return nil
        }
    }
}

#if os(macOS)
/// A second main window while onboarding shows in another one.
struct OnboardingElsewhere: View {
    let continueHere: () -> Void

    var body: some View {
        VStack(spacing: PlainpostTokens.Spacing.m) {
            Text(OnboardingCopy.elsewhere)
                .font(PlainpostTokens.Typography.sheetTitle)
                .multilineTextAlignment(.center)
            OnboardingPrimaryButton(OnboardingCopy.continueHere, identifier: "onboarding.continueHere", action: continueHere)
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(PlainpostTokens.Palette.windowBackground)
        .accessibilityIdentifier("onboarding.elsewhere")
    }
}
#endif

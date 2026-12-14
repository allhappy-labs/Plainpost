import SwiftUI

/// The Plainpost Sync step: what Sync adds, then Turn on (when offered), Use my own server
/// and Not now; "Plainpost Sync is on." with Continue for a device that already syncs.
struct OnboardingSyncPage: View {
    @StateObject private var model: OnboardingSyncModel
    /// Shown when setting up from a server setup file failed.
    let setUpFailure: String?
    /// The device's membership, as the Sync page model has it.
    let isMember: Bool

    init(hooks: OnboardingSyncHooks, setUpFailure: String?, isMember: Bool, advance: @escaping @MainActor () -> Void) {
        _model = StateObject(wrappedValue: OnboardingSyncModel(hooks: hooks, advance: advance))
        self.setUpFailure = setUpFailure
        self.isMember = isMember
    }

    /// The own-server sheet's content height, so the iPhone's sheet fits it.
    @State private var ownServerHeight: CGFloat = 0

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) {
                OnboardingPageHeader(title: OnboardingCopy.title(.sync), lead: OnboardingCopy.Sync.lead)
                if model.isOn {
                    StatusMessage(.success, OnboardingCopy.Sync.isOn)
                        .accessibilityIdentifier("onboarding.sync.on")
                    OnboardingPrimaryButton(OnboardingCopy.continueButton, identifier: "onboarding.sync.continue", action: model.continueOn)
                } else {
                    VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
                        if let setUpFailure {
                            StatusMessage(.error, setUpFailure)
                                .accessibilityIdentifier("onboarding.sync.error")
                        }
                        if model.offersTurnOn {
                            OnboardingPrimaryButton(OnboardingCopy.Sync.turnOn, identifier: "onboarding.sync.turnOn", action: model.turnOn)
                        } else {
                            // Nothing to turn on in this build: going on is the page's one main action.
                            OnboardingPrimaryButton(OnboardingCopy.continueButton, identifier: "onboarding.sync.notNow", action: model.notNow)
                        }
                        #if os(iOS)
                        // Stacked full width, the main choice first: no label is squeezed.
                        syncChoices
                        #else
                        // The Mac's other choices sit at the trailing edge, under the main one.
                        HStack(spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
                            Spacer(minLength: 0)
                            syncChoices
                        }
                        #endif
                    }
                }
            }
            .frame(maxWidth: OnboardingLayout.contentWidth, alignment: .leading)
            .onboardingColumnPadding()
            .padding(.vertical, PlainpostTokens.Spacing.xxl)
            .frame(maxWidth: .infinity)
        }
        .scrollBounceBehavior(.basedOnSize)
        .reportsOnboardingScroll()
        .sheet(isPresented: $model.showsOwnServer, onDismiss: model.sheetDismissed) { ownServerSheet }
        .onChange(of: isMember) { _, member in model.membershipChanged(isMember: member) }
    }

    @ViewBuilder
    private var syncChoices: some View {
        // A label wraps rather than cuts off when it can't fit a line.
        Button(action: model.useOwnServer) { Text(OnboardingCopy.Sync.useOwnServer).fixedSize(horizontal: false, vertical: true) }
            .onboardingSecondaryButtonStyle()
            .accessibilityIdentifier("onboarding.sync.ownServer")
        if model.offersTurnOn {
            Button(action: model.notNow) { Text(OnboardingCopy.Sync.notNow).fixedSize(horizontal: false, vertical: true) }
                .onboardingSecondaryButtonStyle()
                .accessibilityIdentifier("onboarding.sync.notNow")
        }
    }

    /// The existing Sync choices: set up from a server setup file, or join with a code.
    private var ownServerSheet: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.l) {
            SheetHeader(title: OnboardingCopy.Sync.ownServerTitle, subtitle: OnboardingCopy.Sync.ownServerLead)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
                // Labels wrap rather than truncate at large text.
                Button(action: model.setUpOwnServer) {
                    Text(SyncNodeOverview.Action.setUpSyncNode.title).fixedSize(horizontal: false, vertical: true)
                }
                .onboardingSecondaryButtonStyle()
                .accessibilityIdentifier("onboarding.sync.ownServer.setUp")
                Button(action: model.joinWithCode) {
                    Text(SyncNodeOverview.Action.joinWithCode.title).fixedSize(horizontal: false, vertical: true)
                }
                .onboardingSecondaryButtonStyle()
                .accessibilityIdentifier("onboarding.sync.ownServer.join")
            }
            #if os(iOS)
            Button(OnboardingCopy.Sync.cancel) { model.showsOwnServer = false }
                .buttonStyle(.plainpost(.quiet))
                .frame(maxWidth: .infinity)
                .accessibilityIdentifier("onboarding.sync.ownServer.cancel")
            #else
            HStack {
                Spacer()
                Button(OnboardingCopy.Sync.cancel) { model.showsOwnServer = false }
                    .buttonStyle(.plainpost(.quiet))
                    .keyboardShortcut(.cancelAction)
                    .accessibilityIdentifier("onboarding.sync.ownServer.cancel")
            }
            #endif
        }
        .padding(PlainpostTokens.Spacing.xxl)
        #if os(macOS)
        .frame(width: 420) // geometry: the sheet's width on the Mac
        #else
        // The sheet fits its content (large text may take the whole height); the page doesn't
        // show through it.
        .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { ownServerHeight = $0 }
        .presentationDetents(ownServerHeight > 0 ? [.height(ownServerHeight), .large] : [.medium, .large])
        .presentationBackground(PlainpostTokens.Palette.windowBackground)
        #endif
    }
}

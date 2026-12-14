import PlainpostAccounts
import SwiftUI

/// Email-first account setup: one column anchored at the top. The provider list first; then
/// the provider's step: its header, the address, and the route's one action. Progress and
/// failures show at that action, in its button and right above it. Server settings stay
/// collapsed unless the route needs them.
public struct EmailFirstSetupView: View {
    @ObservedObject private var model: EmailFirstSetupModel
    @ObservedObject private var setup: AccountSetupViewModel
    private let onContinue: (() -> Void)?
    private let continueEnabled: Bool
    private let onJoinWithCode: (() -> Void)?
    private let onDone: (() -> Void)?
    @FocusState private var emailFocused: Bool

    /// The step shows its own Back to the provider list. Off under onboarding's header, whose
    /// Back does it, so a screen never has two.
    private let showsProviderBack: Bool
    /// Settings › Add Account: the Mac lays the setup out in the settings pages' column (640 pt,
    /// 32 pt from the sidebar, the same top margin) on the settings canvas, not a centred
    /// 420 pt column, so it lines up with every other page.
    private let inSettings: Bool

    #if os(macOS)
    /// One column for every onboarding page on the Mac (`OnboardingLayout.contentWidth`).
    static let columnWidth: CGFloat = OnboardingLayout.contentWidth
    #else
    static let columnWidth: CGFloat = 420
    #endif
    static let primaryActionID = "setup.primaryAction"
    #if os(iOS)
    private static let stepMarkSize: CGFloat = 44
    static let verticalPadding: CGFloat = PlainpostTokens.Spacing.l
    #else
    private static let stepMarkSize: CGFloat = 52
    /// The Mac's column sits in a tall window: more room above it than the phone's.
    static let verticalPadding: CGFloat = PlainpostTokens.Spacing.xxl * 2
    #endif

    public init(
        model: EmailFirstSetupModel,
        onContinue: (() -> Void)?,
        continueEnabled: Bool = true,
        onJoinWithCode: (() -> Void)?,
        onDone: (() -> Void)? = nil,
        showsProviderBack: Bool = true,
        inSettings: Bool = false
    ) {
        self.showsProviderBack = showsProviderBack
        self.inSettings = inSettings
        self.model = model
        self.setup = model.setup
        self.onContinue = onContinue
        self.continueEnabled = continueEnabled
        self.onJoinWithCode = onJoinWithCode
        self.onDone = onDone
    }

    public var body: some View {
        if inSettings, showsPicker {
            // Settings › Add Account starts as a Settings page: the providers as kit rows.
            AddAccountProviderForm(model: model, onJoinWithCode: onJoinWithCode)
        } else {
            flow
        }
    }

    private var flow: some View {
        ScrollViewReader { scroller in
            ScrollView {
                Group {
                    if showsPicker {
                        picker
                            .transition(.opacity.combined(with: .move(edge: .leading)))
                    } else {
                        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) {
                            header
                            content
                        }
                        .transition(.opacity.combined(with: .move(edge: .trailing)))
                    }
                }
                .modifier(EmailFirstSetupColumn(inSettings: inSettings))
                .frame(maxWidth: .infinity, alignment: inSettings ? .topLeading : .top)
            }
            // Each step is a scroll view of its own, so it opens at offset 0 under the bar: the
            // last step's offset (the keyboard scrolled the guide up to Connect) never carries over.
            .id(scrollIdentity)
            .scrollBounceBehavior(.basedOnSize)
            .scrollDismissesKeyboard(.interactively)
            .reportsOnboardingScroll()
            #if os(iOS)
            // Any field's keyboard (the address, a password) keeps the step's button in sight.
            .onReceive(NotificationCenter.default.publisher(for: UIResponder.keyboardDidShowNotification)) { _ in
                withAnimation(.snappy) { scroller.scrollTo(Self.primaryActionID, anchor: .bottom) }
            }
            #endif
            // The phone's keyboard covers the lower half: keep the step's button in sight.
            .onChange(of: emailFocused) { _, focused in
                guard focused else { return }
                Task { @MainActor in
                    try? await Task.sleep(for: .milliseconds(350))
                    withAnimation(.snappy) { scroller.scrollTo(Self.primaryActionID, anchor: .bottom) }
                }
            }
        }
        .background(inSettings ? PlainpostTokens.Palette.addAccountSettingsCanvas : PlainpostTokens.Palette.windowBackground)
        .animation(.snappy(duration: 0.22), value: model.phase)
        .animation(.snappy(duration: 0.22), value: model.provider)
    }

    /// Which step the column shows: the provider list, a provider's step, or its ready step.
    private var scrollIdentity: String {
        "\(model.provider?.rawValue ?? "list")-\(isConnected ? "ready" : "step")"
    }

    /// No provider picked yet, and nothing under way.
    private var showsPicker: Bool {
        guard model.provider == nil else { return false }
        switch model.phase {
        case .enterEmail: return true
        case .failed: return model.route == nil
        default: return false
        }
    }

    // MARK: Provider picker

    private var picker: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) {
            OnboardingPageHeader(
                title: model.pickerTitle, lead: EmailFirstSetupCopy.pickerSubtitle,
                mark: AnyView(PlainpostAppIconMark(size: 56)))
            VStack(spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
                ForEach(EmailFirstSetupModel.Provider.allCases) { provider in
                    ProviderCard(provider: provider) { model.choose(provider) }
                }
            }
            if let onJoinWithCode {
                Button(EmailFirstSetupCopy.joinWithCode, action: onJoinWithCode)
                    .buttonStyle(.plainpost(.link, size: .inline))
                    .font(PlainpostTokens.Typography.callout)
                    .fixedSize(horizontal: false, vertical: true)
                    .accessibilityIdentifier("setup.joinWithCode")
            }
        }
    }

    // MARK: Provider step

    private var header: some View {
        let provider = model.provider ?? .other
        return VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.l) {
            if showsProviderBack, !isConnected {
                Button {
                    model.showAllProviders()
                } label: {
                    Label(EmailFirstSetupCopy.allProviders, systemImage: "chevron.left")
                        .font(PlainpostTokens.Typography.callout.weight(.medium))
                }
                .buttonStyle(.plain)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .disabled(!model.canUseDifferentEmail)
                .keyboardShortcut(model.phase == .enterEmail ? .cancelAction : nil)
                .accessibilityIdentifier("setup.allProviders")
            }
            OnboardingPageHeader(
                title: model.stepTitle, lead: model.stepDetail,
                mark: AnyView(SetupStepMark(provider: provider, size: Self.stepMarkSize, isDone: isConnected)))
        }
    }

    private var isConnected: Bool {
        if case .connected = model.phase { return true }
        return false
    }

    @ViewBuilder
    private var content: some View {
        switch model.phase {
        case .enterEmail, .detecting:
            enterEmail
        case .failed where model.route == nil:
            enterEmail
        case .connected:
            connected
        case .route, .connecting, .failed:
            if let route = model.route { routeScreen(route) }
        }
    }

    // MARK: Enter email

    private var signsInFromAddressStep: Bool { model.signsInFromAddressStep }

    private var isDetecting: Bool {
        if case .detecting = model.phase { return true }
        return false
    }

    private var enterEmail: some View {
        let provider = model.provider ?? .other
        return VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.l) {
            PlainpostTextField(
                EmailFirstSetupCopy.emailAccessibilityLabel, text: $model.email, prompt: provider.placeholder,
                kind: .email, size: .large, showsTitle: true, focus: $emailFocused, identifier: "setup.email",
                onSubmit: submitEmail)
                .disabled(isDetecting)
            #if os(iOS)
            if signsInFromAddressStep {
                nameField(text: $model.typedName)
            }
            #endif
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
                SetupPrimaryAction(
                    title: model.addressActionTitle, busyTitle: model.busyActionTitle, failure: model.failureMessage,
                    isEnabled: model.canContinue, identifier: "setup.continue", action: submitEmail)
                if isDetecting {
                    Button(EmailFirstSetupCopy.cancel) { model.useDifferentEmail() }
                        .buttonStyle(.plainpost(.quiet))
                        .keyboardShortcut(.cancelAction)
                        .frame(maxWidth: .infinity)
                        .accessibilityIdentifier("setup.detecting.cancel")
                }
            }
            .padding(.top, PlainpostTokens.Spacing.xs)
            if provider == .other {
                Label(EmailFirstSetupCopy.privacy, systemImage: "lock.fill")
                    .font(PlainpostTokens.Typography.footnote)
                    .foregroundStyle(.secondary)
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier(isDetecting ? "setup.detecting" : "setup.address")
        .onAppear { emailFocused = true }
    }

    private func submitEmail() {
        guard model.canContinue, !model.isBusy else { return }
        let signsIn = signsInFromAddressStep
        Task {
            await model.continueWithEmail()
            // Google and Microsoft: the address step's button is the sign-in.
            guard signsIn, model.signsInRightAway, case .route = model.phase else { return }
            await model.connect()
        }
    }

    // MARK: Routes

    @ViewBuilder
    private func routeScreen(_ route: MailSetupRoute) -> some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xl) {
            addressRow
            #if os(iOS)
            if !signsInFromAddressStep { nameField(text: $setup.displayName).disabled(model.isBusy) }
            #endif
            switch route {
            case .google:
                // Not reached: Gmail connects with an app password (`EmailFirstSetupModel.setupRoute`), here and
                // on a Sync Node. A stale route says so rather than starting a Google sign-in for mail.
                unavailable(model.unavailableMessage ?? AccountSetupViewModel.googleSignInUnavailableMessage)
            case .microsoft:
                if let message = model.unavailableMessage {
                    unavailable(message)
                } else {
                    VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                        SetupPrimaryAction(
                            title: EmailFirstSetupCopy.continueWithMicrosoft, busyTitle: model.busyActionTitle,
                            failure: model.failureMessage, instruction: model.busyInstruction, isEnabled: true,
                            identifier: "setup.microsoft", action: connect)
                        // A picked Microsoft says this in the header already.
                        // The browser's sign-in can be left while it waits.
                        if model.busyActionTitle != nil, model.canUseDifferentEmail {
                            Button(EmailFirstSetupCopy.cancel) { model.useDifferentEmail() }
                                .buttonStyle(.plainpost(.quiet))
                                .keyboardShortcut(.cancelAction)
                                .frame(maxWidth: .infinity)
                                .accessibilityIdentifier("setup.microsoft.cancel")
                        }
                        if !signsInFromAddressStep {
                            Text(EmailFirstSetupCopy.microsoftDetail)
                                .font(PlainpostTokens.Typography.footnote)
                                .foregroundStyle(.secondary)
                                .fixedSize(horizontal: false, vertical: true)
                        }
                    }
                }
            case .appPassword(let guide):
                AppPasswordGuideView(
                    guide: guide, password: $setup.appPassword, signInAddress: $setup.appPasswordSignInAddress,
                    isBusy: model.isBusy, onSubmit: connect)
                connectAction
            case .password(_, let providerName):
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                    if let providerName {
                        Text(EmailFirstSetupCopy.signingInTo(providerName))
                            .font(PlainpostTokens.Typography.headline)
                    }
                    PlainpostTextField(
                        EmailFirstSetupCopy.passwordLabel, text: $setup.imapPassword, kind: .password, size: .large,
                        showsTitle: true, identifier: "setup.password", onSubmit: connect)
                        // Held, not disabled, while it is checked: a disabled secure field shows blank.
                        .allowsHitTesting(!model.isBusy)
                    if let line = model.discoveredServersLine {
                        // Server settings, right below, changes them.
                        Text(line)
                            .font(PlainpostTokens.Typography.footnote)
                            .foregroundStyle(.secondary)
                            .fixedSize(horizontal: false, vertical: true)
                            .accessibilityIdentifier("setup.discoveredServers")
                    }
                }
                ServerSettingsDisclosure(model: model)
                connectAction
            case .serverSettings:
                if let note = model.note {
                    Label(note, systemImage: "info.circle")
                        .font(PlainpostTokens.Typography.callout)
                        .accessibilityIdentifier("setup.note")
                }
                ServerSettingsDisclosure(model: model)
                connectAction
            }
        }
    }

    #if os(iOS)
    /// An iPhone doesn't know its owner's name: it starts from the address, and is theirs to set.
    private func nameField(text: Binding<String>) -> some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
            PlainpostTextField(
                EmailFirstSetupCopy.nameLabel, text: text, kind: .name, size: .large, showsTitle: true,
                identifier: "setup.name")
            Text(EmailFirstSetupCopy.nameDetail)
                .font(PlainpostTokens.Typography.footnote)
                .foregroundStyle(.secondary)
        }
    }
    #endif

    /// The address on a line of its own, whole (it wraps rather than truncates), with Change
    /// under it.
    private var addressRow: some View {
        HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.m) {
            Image(systemName: "envelope.fill")
                .font(PlainpostTokens.Typography.callout)
                .foregroundStyle(.secondary)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                Text(identifier: setup.email.isEmpty ? model.email : setup.email)
                    .font(PlainpostTokens.Typography.headline)
                    .identifierWrapping()
                    .textSelection(.enabled)
                    .accessibilityIdentifier("setup.address.email")
                if model.showsChangeAddress {
                    Button(EmailFirstSetupCopy.change) { model.useDifferentEmail() }
                        .buttonStyle(.plainpost(.link, size: .inline))
                        .font(PlainpostTokens.Typography.callout.weight(.medium))
                        .accessibilityLabel(EmailFirstSetupCopy.useDifferentEmail)
                        .accessibilityIdentifier("setup.useDifferentEmail")
                }
            }
            Spacer(minLength: 0)
        }
        .padding(.horizontal, PlainpostTokens.Spacing.l)
        .padding(.vertical, PlainpostTokens.Spacing.m)
        .frame(maxWidth: .infinity, alignment: .leading)
        .plainpostSurface(.panel, radius: PlainpostTokens.Radius.control)
        .accessibilityElement(children: .contain)
    }

    @ViewBuilder
    private func unavailable(_ message: String) -> some View {
        StatusMessage(.warning, message)
            .accessibilityIdentifier("setup.unavailable")
        ServerSettingsDisclosure(model: model)
        if model.showsConnect { connectAction }
    }

    private var connectAction: some View {
        SetupPrimaryAction(
            title: EmailFirstSetupCopy.connect, busyTitle: model.busyActionTitle, failure: model.failureMessage,
            isEnabled: !isConnectIncomplete, identifier: "setup.connect", action: connect)
    }

    private var isConnectIncomplete: Bool {
        switch model.route {
        case .appPassword?: setup.isConnectDisabled
        default:
            setup.imapHost.isEmpty || setup.smtpHost.isEmpty || setup.username.isEmpty || setup.imapPassword.isEmpty
                || (!model.isSameAsIncoming && setup.smtpPassword.isEmpty)
        }
    }

    private func connect() {
        guard !model.isBusy else { return }
        Task { await model.connect() }
    }

    // MARK: Connected

    /// The account is in: Continue (or Done in Settings) first, Add Another Account under it.
    private var connected: some View {
        OnboardingActionStack {
            if let onContinue {
                Button(action: onContinue) { OnboardingButtonLabel(EmailFirstSetupCopy.continueButton) }
                    .buttonStyle(.plainpost(.primary, size: .large, fillsWidth: OnboardingLayout.buttonsFillWidth))
                    .keyboardShortcut(.defaultAction)
                    .disabled(!continueEnabled)
                    .accessibilityIdentifier("setup.connected.continue")
            } else if let onDone {
                Button(action: onDone) { OnboardingButtonLabel(EmailFirstSetupCopy.done) }
                    .buttonStyle(.plainpost(.primary, size: .large, fillsWidth: OnboardingLayout.buttonsFillWidth))
                    .keyboardShortcut(.defaultAction)
                    .accessibilityIdentifier("setup.done")
            }
        } secondary: {
            Button { model.addAnother() } label: { OnboardingButtonLabel(EmailFirstSetupCopy.addAnother) }
                .buttonStyle(.plainpost(.secondary, size: .large, fillsWidth: OnboardingLayout.buttonsFillWidth))
                .accessibilityIdentifier("setup.addAnother")
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("setup.ready")
    }
}

/// Settings › Add Account's first page, a kit form like every other Settings page: the page
/// header (Mac), then one card of provider rows (the provider's mark, its name over what it
/// covers, the chevron) with the explanation in the footer.
private struct AddAccountProviderForm: View {
    @ObservedObject var model: EmailFirstSetupModel
    let onJoinWithCode: (() -> Void)?

    var body: some View {
        PlainpostForm(layout: .page) {
            AddAccountHeaderSection(title: model.pickerTitle)
            FormSection(footer: EmailFirstSetupCopy.pickerSubtitle) {
                ForEach(EmailFirstSetupModel.Provider.allCases) { provider in
                    FormLink(provider.name, action: { model.choose(provider) }) {
                        HStack(spacing: PlainpostTokens.Spacing.m) {
                            ProviderMark(provider: provider, size: FormPlatform.current == .mac ? 24 : 30)
                            FormRowLabel(provider.name, subtitle: provider.providers)
                            Spacer(minLength: 0)
                        }
                    }
                    .accessibilityLabel("\(provider.name), \(provider.providers)")
                    .accessibilityIdentifier("setup.provider.\(provider.rawValue)")
                }
            }
            if let onJoinWithCode {
                FormSection {
                    FormLink(EmailFirstSetupCopy.joinWithCode, action: onJoinWithCode)
                        .accessibilityIdentifier("setup.joinWithCode")
                }
            }
        }
    }
}

/// The Mac's page header over Add Account's form (the iPhone's is the navigation title).
private struct AddAccountHeaderSection: View {
    let title: String

    var body: some View {
        #if os(macOS)
        SettingsHeaderSection(title: title, detail: "", systemImage: "plus.circle", tint: PlainpostTokens.Palette.accent)
        #else
        EmptyView()
        #endif
    }
}

/// A step's one action: its failure right above it, and while it works, the progress in the
/// button in place of its title (still the accent, but not tappable).
private struct SetupPrimaryAction: View {
    let title: String
    let busyTitle: String?
    let failure: String?
    var instruction: String? = nil
    let isEnabled: Bool
    let identifier: String
    let action: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            if let instruction {
                StatusMessage(.info, instruction)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .accessibilityIdentifier("setup.instruction")
            }
            if let failure {
                StatusMessage(.error, failure)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .accessibilityIdentifier("setup.error")
                    .transition(.opacity)
            }
            Button(action: action) {
                HStack(spacing: PlainpostTokens.Spacing.s) {
                    if busyTitle != nil {
                        ProgressView()
                            .controlSize(.small)
                            .tint(.white)
                            // The Mac draws its spinner in the label colour: light, on the accent.
                            .environment(\.colorScheme, .dark)
                    }
                    Text(busyTitle ?? title)
                        .multilineTextAlignment(.center)
                        .fixedSize(horizontal: false, vertical: true)
                }
                // Room above and below a label that wraps at large text.
                .padding(.vertical, PlainpostTokens.Spacing.xs)
                .frame(maxWidth: OnboardingLayout.buttonsFillWidth ? .infinity : nil)
            }
            .buttonStyle(.plainpost(.primary, size: .large, fillsWidth: OnboardingLayout.buttonsFillWidth))
            // The Mac's page actions sit at the trailing edge, at their label's width.
            .frame(maxWidth: .infinity, alignment: .trailing)
            .keyboardShortcut(busyTitle == nil ? .defaultAction : nil)
            .disabled(busyTitle == nil && !isEnabled)
            .allowsHitTesting(busyTitle == nil)
            .id(EmailFirstSetupView.primaryActionID)
            .accessibilityIdentifier(busyTitle == nil ? identifier : "setup.status")
            .accessibilityAddTraits(busyTitle == nil ? [] : .updatesFrequently)
        }
        // VoiceOver hears a failure as it appears, wherever its focus is.
        .onChange(of: failure) { _, message in
            guard let message else { return }
            AccessibilityNotification.Announcement(message).post()
        }
    }
}

/// A provider's tile over its step's title; with a check on it once the account is in.
private struct SetupStepMark: View {
    let provider: EmailFirstSetupModel.Provider
    let size: CGFloat
    let isDone: Bool

    var body: some View {
        ProviderMark(provider: provider, size: size)
            .overlay(alignment: .bottomTrailing) {
                if isDone {
                    Image(systemName: "checkmark.circle.fill")
                        .symbolRenderingMode(.palette)
                        .foregroundStyle(.white, PlainpostTokens.Palette.statusSuccess)
                        .font(PlainpostTokens.Typography.glyph(size * 0.42, weight: .semibold))
                        .background(Circle().fill(PlainpostTokens.Palette.windowBackground).padding(-2))
                        // geometry: the badge sits over the tile's corner
                        .offset(x: size * 0.16, y: size * 0.16)
                        .transition(.scale.combined(with: .opacity))
                        .accessibilityHidden(true)
                }
            }
    }
}

/// The setup's column: centred at 420 pt (onboarding, the iPhone), or on the Mac in Settings
/// the settings form's own column, so Add Account is as wide and as high as the other pages.
private struct EmailFirstSetupColumn: ViewModifier {
    let inSettings: Bool

    func body(content: Content) -> some View {
        #if os(macOS)
        if inSettings {
            content
                .frame(maxWidth: SettingsGroupMetrics.columnWidth, alignment: .leading)
                .padding(.leading, SettingsGroupMetrics.columnLeading)
                .padding(.trailing, SettingsGroupMetrics.columnTrailing)
                .padding(.top, SettingsGroupMetrics.columnTop)
                .padding(.bottom, SettingsGroupMetrics.columnBottom)
        } else {
            centred(content)
        }
        #else
        centred(content)
        #endif
    }

    private func centred(_ content: Content) -> some View {
        content
            .frame(maxWidth: EmailFirstSetupView.columnWidth, alignment: .leading)
            .onboardingColumnPadding()
            .padding(.vertical, EmailFirstSetupView.verticalPadding)
    }
}

/// Hosts the email-first setup over an `AccountSetupViewModel` that a
/// surface already owns (Settings › Add Account).
struct EmailFirstSetupHost: View {
    @StateObject private var model: EmailFirstSetupModel
    private let onDone: (() -> Void)?
    private let inSettings: Bool

    init(viewModel: AccountSetupViewModel, onDone: (() -> Void)? = nil, inSettings: Bool = false) {
        _model = StateObject(wrappedValue: EmailFirstSetupModel(
            setup: viewModel, detector: ProcessProviderDetector()))
        self.onDone = onDone
        self.inSettings = inSettings
    }

    var body: some View {
        EmailFirstSetupView(
            model: model, onContinue: nil, onJoinWithCode: nil, onDone: onDone, inSettings: inSettings)
    }
}

extension View {
    /// The phone's margins; the Mac's column sits in a wide window.
    @ViewBuilder
    func onboardingColumnPadding() -> some View {
        #if os(iOS)
        padding(.horizontal, PlainpostTokens.Spacing.xxl)
        #else
        self
        #endif
    }
}

extension PlainpostTokens.Palette {
    /// Settings › Add Account's background: the Mac's settings canvas, under every settings
    /// page; the iPhone keeps the setup's own.
    static var addAccountSettingsCanvas: Color {
        #if os(macOS)
        settingsCanvas
        #else
        windowBackground
        #endif
    }
}

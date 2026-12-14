import PlainpostAI
import PlainpostCore
import SwiftUI

/// The AI step: the three choices with their privacy lines and the profile on the left, the
/// live "Write with AI" demo on the right (hidden with Off). On the Mac the demo stays at the
/// top of the window while the longer left column scrolls past it.
struct OnboardingAIPage: View {
    @ObservedObject var model: OnboardingAIModel
    @ObservedObject var settings: AIProviderSettingsViewModel
    let onContinue: () -> Void
    #if os(macOS)
    @State private var scrolled: CGFloat = 0
    @State private var leftHeight: CGFloat = 0
    @State private var demoHeight: CGFloat = 0
    #endif

    static let width: CGFloat = 900

    init(model: OnboardingAIModel, onContinue: @escaping () -> Void) {
        self.model = model
        self.settings = model.settings
        self.onContinue = onContinue
    }

    var body: some View {
        ScrollView {
            #if os(macOS)
            // geometry: the two columns and their gutter, inside the AI page's width
            HStack(alignment: .top, spacing: 40) {
                left
                    .frame(width: model.showsDemo ? 440 : OnboardingLayout.contentWidth)
                    .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { leftHeight = $0 }
                if model.showsDemo {
                    OnboardingAIDemo(model: model, demo: model.demo)
                        .frame(width: 400)
                        .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { demoHeight = $0 }
                        .offset(y: Self.pinnedDemoOffset(scrolled: scrolled, columnHeight: leftHeight, demoHeight: demoHeight))
                        .transition(.opacity)
                }
            }
            .padding(.vertical, PlainpostTokens.Spacing.xxl)
            .frame(maxWidth: .infinity)
            .animation(.snappy(duration: 0.2), value: model.showsDemo)
            #else
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) {
                left
                if model.showsDemo {
                    OnboardingAIDemo(model: model, demo: model.demo)
                        .transition(.opacity)
                }
            }
            .onboardingColumnPadding()
            .padding(.vertical, PlainpostTokens.Spacing.xxl)
            .animation(.snappy(duration: 0.2), value: model.showsDemo)
            #endif
        }
        .scrollBounceBehavior(.basedOnSize)
        #if os(macOS)
        .onScrollGeometryChange(for: CGFloat.self) { $0.contentOffset.y + $0.contentInsets.top } action: { _, offset in
            scrolled = offset
        }
        #endif
        .reportsOnboardingScroll()
        // Another device's profile may have arrived since the step was made (a join on Add
        // your email); until the user types, the step shows what is stored.
        .onAppear(perform: model.reloadStoredProfile)
    }

    /// How far the Mac's demo moves down so it stays at the top of the window: as far as the page
    /// has scrolled, but never past the bottom of the left column (nor up, in the bounce above it).
    static func pinnedDemoOffset(scrolled: CGFloat, columnHeight: CGFloat, demoHeight: CGFloat) -> CGFloat {
        min(max(0, scrolled), max(0, columnHeight - demoHeight))
    }

    private var left: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xl + PlainpostTokens.Spacing.xxs) {
            OnboardingPageHeader(title: OnboardingCopy.title(.ai), lead: OnboardingCopy.AI.lead)
            VStack(spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
                ForEach(OnboardingAIChoice.allCases) { choice in
                    choiceCard(choice)
                }
            }
            profile
            if model.choice != .off, let autoDrafts = settings.autoDrafts {
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                    Toggle(isOn: $model.autoDraftsOn) {
                        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                            Text(OnboardingCopy.AI.autoDrafts).font(PlainpostTokens.Typography.headline)
                            Text(OnboardingCopy.AI.autoDraftsDetail).font(PlainpostTokens.Typography.callout).foregroundStyle(.secondary)
                        }
                    }
                    .accessibilityIdentifier("onboarding.ai.autoDrafts")
                    Text(model.autoDraftsPrivacy(cap: autoDrafts.dailyCap))
                        .font(PlainpostTokens.Typography.footnote).foregroundStyle(.secondary)
                }
            }
            if let error = model.saveError {
                StatusMessage(.error, error)
                    .accessibilityIdentifier("onboarding.ai.error")
            }
            OnboardingPrimaryButton(OnboardingCopy.continueButton, identifier: "onboarding.ai.continue", action: onContinue)
                .disabled(model.needsKey)
                .help(model.needsKey ? model.keyMissingMessage : "")
        }
    }

    private func choiceCard(_ choice: OnboardingAIChoice) -> some View {
        let selected = model.choice == choice
        let enabled = model.isEnabled(choice)
        let detail = choice == .foundation ? model.appleIntelligenceUnavailableReason ?? model.privacyLine(choice)
            : model.privacyLine(choice)
        return VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            Button { model.select(choice) } label: {
                HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.m) {
                    Image(systemName: selected ? "largecircle.fill.circle" : "circle")
                        .foregroundStyle(selected ? PlainpostTokens.Palette.accent : .secondary)
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.l))
                    VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                        Text(OnboardingCopy.AI.choiceTitle(choice))
                            .font(PlainpostTokens.Typography.headline)
                        Text(detail)
                            .font(PlainpostTokens.Typography.callout)
                            .foregroundStyle(.secondary)
                            // Wraps: the own-key line names the vendor and runs long.
                            .fixedSize(horizontal: false, vertical: true)
                    }
                    Spacer(minLength: 0)
                }
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .disabled(!enabled)
            .accessibilityIdentifier("onboarding.ai.choice.\(choice.rawValue)")
            .accessibilityAddTraits(selected ? .isSelected : [])
            if selected, choice == .ownKey {
                keyForm
                    .padding(.leading, PlainpostTokens.Spacing.xxl + PlainpostTokens.Spacing.s)
            }
        }
        .padding(PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs)
        .selectableCard(isSelected: selected, isEnabled: enabled)
    }

    /// The vendor, then its key and model, the same fields Settings › AI shows.
    private var keyForm: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            // Segments while every vendor's name fits whole; a menu at large text.
            ViewThatFits(in: .horizontal) {
                vendorPicker.pickerStyle(.segmented)
                vendorPicker.pickerStyle(.menu)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            RemoteAIProviderFields(provider: model.ownKey, context: .onboarding)
                .id(model.ownKeyVendor)
        }
    }

    private var vendorPicker: some View {
        Picker(OnboardingCopy.AI.vendorPicker, selection: Binding(
            get: { model.ownKeyVendor },
            set: { model.selectVendor($0) }
        )) {
            ForEach(AIProviderSettingsViewModel.remoteVendorOrder, id: \.self) { Text($0.displayName).tag($0) }
        }
        .labelsHidden()
        .accessibilityIdentifier("onboarding.ai.vendor")
    }

    private var profile: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            Text(OnboardingCopy.AI.profileTitle)
                .font(PlainpostTokens.Typography.sheetTitle)
            field(OnboardingCopy.AI.name, text: $model.name, kind: .name, id: "onboarding.ai.name")
            ViewThatFits(in: .horizontal) {
                HStack(spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) { workFields }
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) { workFields }
            }
            PlainpostTextField(
                OnboardingCopy.AI.about, text: $model.about, prompt: OnboardingCopy.AI.aboutPrompt,
                showsTitle: true, axis: .vertical, lineLimit: 2...4, identifier: "onboarding.ai.about"
            )
        }
    }

    @ViewBuilder
    private var workFields: some View {
                field(OnboardingCopy.AI.jobTitle, text: $model.jobTitle, kind: .text, id: "onboarding.ai.jobTitle")
                field(OnboardingCopy.AI.company, text: $model.company, kind: .text, id: "onboarding.ai.company")
    }

    /// A caption above the field, so a prefilled Name still says what it is.
    private func field(_ title: String, text: Binding<String>, kind: PlainpostFieldKind, id: String) -> some View {
        // The title above names the field; no repeated placeholder.
        PlainpostTextField(title, text: text, prompt: "", kind: kind, size: .large, showsTitle: true, identifier: id)
    }
}

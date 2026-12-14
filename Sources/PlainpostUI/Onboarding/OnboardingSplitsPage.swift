import PlainpostCore
import SwiftUI

/// Choose your splits: a checklist of the split library, categories first, then Smart Inbox
/// labels. No counts or previews.
struct OnboardingSplitsPage: View {
    @StateObject private var model: OnboardingSplitsModel
    @State private var error: String?
    let advance: () -> Void

    init(splits: InboxSplitsModel, aiIsOff: Bool, advance: @escaping () -> Void) {
        _model = StateObject(wrappedValue: OnboardingSplitsModel(splits: splits, aiIsOff: aiIsOff))
        self.advance = advance
    }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xl + PlainpostTokens.Spacing.xxs) {
                OnboardingPageHeader(title: OnboardingCopy.title(.splits), lead: OnboardingCopy.Splits.lead)
                VStack(spacing: 0) {
                    ForEach(Array(model.choices.enumerated()), id: \.element.id) { index, choice in
                        // geometry: the divider starts under the title, past the Mac's checkbox
                        if index > 0 { Divider().padding(.leading, Self.dividerInset) }
                        row(choice)
                    }
                }
                .plainpostSurface(.panel)
                if let error {
                    StatusMessage(.error, error)
                }
                if model.loadFailed {
                    ValueActionRow(spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
                        StatusMessage(.error, OnboardingCopy.Splits.loadFailed)
                    } action: {
                        Button(OnboardingCopy.Splits.tryAgain) { Task { await model.load() } }
                            .buttonStyle(.plainpost(.secondary, size: .small))
                            .accessibilityIdentifier("onboarding.splits.retry")
                    }
                }
                OnboardingPrimaryButton(OnboardingCopy.continueButton, identifier: "onboarding.splits.continue") {
                    do {
                        try model.confirm()
                        advance()
                    } catch {
                        self.error = OnboardingCopy.Splits.splitFailed
                    }
                }
                .disabled(!model.isLoaded)
            }
            .frame(maxWidth: OnboardingLayout.contentWidth)
            .onboardingColumnPadding()
            .padding(.vertical, PlainpostTokens.Spacing.xxl)
            .frame(maxWidth: .infinity)
        }
        .scrollBounceBehavior(.basedOnSize)
        .reportsOnboardingScroll()
        .task { await model.loadWhenConnected() }
    }

    #if os(macOS)
    private static let dividerInset: CGFloat = 44
    #else
    private static let dividerInset: CGFloat = PlainpostTokens.Spacing.l
    #endif

    private func row(_ choice: InboxSplitChoice) -> some View {
        let note = model.disabledNote(choice.id)
        let enabled = note == nil
        return Toggle(isOn: Binding(
            get: { model.ticked.contains(choice.id) },
            set: { _ in model.toggle(choice.id) }
        )) {
            // The note beside the title while both fit on one line, else under it.
            ValueActionRow {
                Text(choice.title)
            } action: {
                if let note {
                    Text(note)
                        .font(PlainpostTokens.Typography.callout)
                        .foregroundStyle(.secondary)
                }
            }
        }
        #if os(macOS)
        .toggleStyle(.checkbox)
        #endif
        .disabled(!enabled)
        .padding(.horizontal, PlainpostTokens.Spacing.l)
        .padding(.vertical, PlainpostTokens.Spacing.m)
        .accessibilityIdentifier("onboarding.splits.\(choice.id.rawValue)")
    }
}

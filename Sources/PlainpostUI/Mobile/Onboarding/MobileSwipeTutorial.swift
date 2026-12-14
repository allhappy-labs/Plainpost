#if os(iOS)
import SwiftUI

/// Swipes on demo cards, in a real list with the same swipe styling as the mail. It takes nothing
/// but an ending: no mail action can be reached from here.
struct MobileSwipeTutorial: View {
    let finish: () -> Void
    @State private var model: MobileSwipeTutorialModel
    @State private var showsPicker = false
    @State private var toast: String?
    @ScaledMetric(relativeTo: .headline) private var cardHeight: CGFloat = 84

    init(aiIsOff: Bool, finish: @escaping () -> Void) {
        _model = State(initialValue: MobileSwipeTutorialModel(aiIsOff: aiIsOff))
        self.finish = finish
    }

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            switch model.step {
            case .remindMe:
                heading(OnboardingCopy.SwipeTutorial.remindTitle, OnboardingCopy.SwipeTutorial.remindLead)
                card(OnboardingCopy.SwipeTutorial.remindCardSender, OnboardingCopy.SwipeTutorial.remindCardSubject)
                    .accessibilityElement(children: .contain)
                    .accessibilityIdentifier("onboarding.tutorial.step.remind")
            case .done:
                heading(OnboardingCopy.SwipeTutorial.doneTitle, OnboardingCopy.SwipeTutorial.doneLead)
                card(OnboardingCopy.SwipeTutorial.doneCardSender, OnboardingCopy.SwipeTutorial.doneCardSubject)
                    .accessibilityElement(children: .contain)
                    .accessibilityIdentifier("onboarding.tutorial.step.done")
            case .autoDrafts:
                autoDrafts
            case .recap:
                recap
            }
            if let toast {
                Label(toast, systemImage: "checkmark.circle.fill")
                    .font(PlainpostTokens.Typography.callout.weight(.medium))
                    .padding(.horizontal, PlainpostTokens.Spacing.m)
                    .padding(.vertical, PlainpostTokens.Spacing.s)
                    .background(.regularMaterial, in: Capsule())
                    .frame(maxWidth: .infinity)
                    .transition(.opacity)
                    .accessibilityIdentifier("onboarding.tutorial.toast")
            }
            Spacer(minLength: 0)
        }
        .padding(.horizontal, PlainpostTokens.Spacing.xxl)
        .padding(.top, PlainpostTokens.Spacing.m)
        .animation(.snappy(duration: 0.25), value: model)
        .sheet(isPresented: $showsPicker) { picker }
    }

    private func heading(_ title: String, _ lead: String) -> some View {
        OnboardingPageHeader(title: title, lead: lead)
    }

    /// One row in a real list, so the swipe is the real one.
    private func card(_ sender: String, _ subject: String) -> some View {
        List {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                Text(sender).font(PlainpostTokens.Typography.headline)
                Text(subject).font(PlainpostTokens.Typography.callout).foregroundStyle(.secondary)
            }
            .padding(.vertical, PlainpostTokens.Spacing.xs)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityElement(children: .combine)
            .accessibilityIdentifier("onboarding.tutorial.card")
            .listRowSeparator(.hidden)
            .swipeActions(edge: .leading, allowsFullSwipe: true) {
                if model.step == .remindMe {
                    Button { showsPicker = true } label: { Label(OnboardingCopy.SwipeTutorial.remindAction, systemImage: "clock") }
                        .tint(.indigo)
                }
            }
            .swipeActions(edge: .trailing, allowsFullSwipe: true) {
                if model.step == .done {
                    Button { doneSwiped() } label: { Label(OnboardingCopy.SwipeTutorial.doneAction, systemImage: "checkmark") }
                        .tint(.green)
                }
            }
        }
        .listStyle(.plain)
        .scrollDisabled(true)
        .frame(height: cardHeight)
        .clipShape(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous))
        .plainpostSurface(.card)
    }

    /// The real picker's shape, with the one row a demo needs.
    private var picker: some View {
        NavigationStack {
            List {
                Button(OnboardingCopy.SwipeTutorial.pickerRow) {
                    showsPicker = false
                    say(OnboardingCopy.SwipeTutorial.remindToast)
                    model.advance()
                }
                .accessibilityIdentifier("onboarding.tutorial.pickerRow")
            }
            .navigationTitle(OnboardingCopy.SwipeTutorial.remindAction)
            .navigationBarTitleDisplayMode(.inline)
        }
        .presentationDetents([.fraction(0.3), .medium])
    }

    private func doneSwiped() {
        say(OnboardingCopy.SwipeTutorial.doneToast)
        model.advance()
    }

    private func say(_ line: String) {
        toast = line
        Task {
            try? await Task.sleep(for: .seconds(2))
            if toast == line { toast = nil }
        }
    }

    private var autoDrafts: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.l) {
            heading(OnboardingCopy.SwipeTutorial.draftsTitle, OnboardingCopy.SwipeTutorial.draftsLead)
            Text(model.draft)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(PlainpostTokens.Spacing.m)
                .onboardingDraftWell()
                .accessibilityIdentifier("onboarding.tutorial.draft")
            ViewThatFits(in: .horizontal) {
                HStack(spacing: PlainpostTokens.Spacing.s) { chips }
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) { chips }
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier("onboarding.tutorial.chips")
            continueButton { model.advance() }
        }
    }

    private var chips: some View {
        ForEach(Array(MobileSwipeTutorialModel.chips.enumerated()), id: \.offset) { index, chip in
            Button(chip.title) { model.choose(chip: index) }
                .buttonStyle(.plainpost(.secondary))
                .accessibilityIdentifier("onboarding.tutorial.chip.\(index)")
        }
    }

    private var recap: some View {
        TutorialRecapCard(recap: .swipe, action: finish)
    }

    private func continueButton(_ action: @escaping () -> Void) -> some View {
        OnboardingPrimaryButton(OnboardingCopy.continueButton, identifier: "onboarding.tutorial.continue", action: action)
    }
}

/// Default mail app, on an iPhone: only the system's own setting can change it. Shown only by a
/// build with Apple's mail-client entitlement: without it Plainpost isn't in the system's list.
struct MobileDefaultMailAppPage: View {
    let advance: () -> Void
    @Environment(\.openURL) private var openURL

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.l) {
            OnboardingPageHeader(title: OnboardingCopy.Devices.defaultMailTitle, lead: OnboardingCopy.Devices.defaultMailLead)
            Button {
                if let url = URL(string: UIApplication.openDefaultApplicationsSettingsURLString) { openURL(url) }
            } label: {
                Text(OnboardingCopy.Devices.openSystemSettings)
            }
            .onboardingSecondaryButtonStyle()
            .accessibilityIdentifier("onboarding.defaultMail.open")
            OnboardingPrimaryButton(OnboardingCopy.continueButton, identifier: "onboarding.defaultMail.continue", action: advance)
            Spacer(minLength: 0)
        }
        .padding(PlainpostTokens.Spacing.xxl)
    }
}

/// Get Me To Zero at the end of onboarding: waits for the first sync, with Skip as the way out,
/// and goes by itself when it has finished and there is nothing to mark.
struct MobileOnboardingGetMeToZero: View {
    let make: () -> GetMeToZeroModel?
    let firstSyncFinished: () async -> Bool
    let finish: () -> Void
    @State private var model: GetMeToZeroModel?
    @State private var isReady = false
    @State private var waiter = GetMeToZeroStepWaiter()

    var body: some View {
        Group {
            if isReady, let model {
                GetMeToZeroSheet(model: model, dismiss: finish).padding(.horizontal, PlainpostTokens.Spacing.s)
            } else {
                VStack(spacing: PlainpostTokens.Spacing.m) {
                    LoadingRow(OnboardingCopy.Tutorial.waiting)
                    Button(OnboardingCopy.skip, action: finish)
                        .buttonStyle(.plainpost(.quiet))
                        .padding(.top, PlainpostTokens.Spacing.s)
                        .accessibilityIdentifier("onboarding.skip")
                }
                .frame(maxWidth: .infinity, maxHeight: .infinity)
            }
        }
        .task {
            let model = make()
            self.model = model
            guard let model else { return finish() }
            let next = await waiter.wait(firstSyncFinished: firstSyncFinished) {
                await model.refresh()
                return model.conversationCount
            }
            switch next {
            case .show?: isReady = true
            case .finish?: finish()
            case .wait?, nil: break
            }
        }
    }
}

#endif

import SwiftUI

/// The tour's last step on both apps: "You're set", what to remember and the way on. The Mac's
/// keyboard tour shows it as a small card over the mail (its keys, then Get started, which leads
/// to Get Me To Zero); the iPhone's swipe tutorial as its last page (the two swipes, where to
/// change them, then Continue). Pure, so one test covers both.
struct TutorialRecap: Equatable {
    enum Style: Equatable {
        /// A floating card over the mail (the Mac).
        case card
        /// A page of the tutorial (the iPhone).
        case page
    }

    /// What leads a row: the keys to press, or the gesture's symbol.
    enum Lead: Equatable {
        case keys(String)
        case symbol(String)
    }

    struct Row: Equatable {
        let lead: Lead
        let title: String
    }

    let style: Style
    let rows: [Row]
    var note: String?
    let buttonTitle: String
    let identifier: String
    let buttonIdentifier: String

    var title: String { OnboardingCopy.Tutorial.recapTitle }

    /// The keyboard tour's recap: its rows' keys, then Get started.
    static func keyboard(_ rows: [(keys: String, title: String)]) -> TutorialRecap {
        TutorialRecap(
            style: .card,
            rows: rows.map { Row(lead: .keys($0.keys), title: $0.title) },
            buttonTitle: OnboardingCopy.Tutorial.getStarted,
            identifier: "tutorial.recap",
            buttonIdentifier: "tutorial.recap.continue"
        )
    }

    /// The swipe tutorial's recap: right for Remind Me, left for Done, and where to change them.
    static let swipe = TutorialRecap(
        style: .page,
        rows: [
            Row(lead: .symbol("clock"), title: OnboardingCopy.SwipeTutorial.recapRemind),
            Row(lead: .symbol("checkmark"), title: OnboardingCopy.SwipeTutorial.recapDone),
        ],
        note: OnboardingCopy.SwipeTutorial.recapCustomize,
        buttonTitle: OnboardingCopy.continueButton,
        identifier: "onboarding.tutorial.recap",
        buttonIdentifier: "onboarding.tutorial.continue"
    )
}

/// The recap, drawn from a `TutorialRecap`: a card on the overlay surface, or a page.
struct TutorialRecapCard: View {
    let recap: TutorialRecap
    let action: () -> Void

    // geometry: the floating card's width, and the recap's key face (larger than a hint
    // keycap: these are the keys to remember)
    private static let cardWidth: CGFloat = 300
    private static let keyMinWidth: CGFloat = 34
    private static let keyMinHeight: CGFloat = 26

    init(recap: TutorialRecap, action: @escaping () -> Void) {
        self.recap = recap
        self.action = action
    }

    var body: some View {
        switch recap.style {
        case .card:
            content
                .padding(PlainpostTokens.Spacing.xxl)
                .frame(width: Self.cardWidth)
                .plainpostSurface(.overlay, radius: PlainpostTokens.Radius.panel)
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier(recap.identifier)
        case .page:
            content
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier(recap.identifier)
        }
    }

    private var content: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.l) {
            Text(recap.title)
                .font(recap.style == .card ? PlainpostTokens.Typography.sheetTitle : PlainpostTokens.Typography.pageTitle)
                .accessibilityAddTraits(.isHeader)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
                ForEach(recap.rows, id: \.title) { row in
                    HStack(spacing: PlainpostTokens.Spacing.m) {
                        lead(row.lead)
                        Text(row.title).fixedSize(horizontal: false, vertical: true)
                    }
                    .accessibilityElement(children: .combine)
                }
            }
            if let note = recap.note {
                Text(note)
                    .font(PlainpostTokens.Typography.footnote)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
            Button(action: action) {
                Text(recap.buttonTitle)
            }
            .buttonStyle(.plainpost(.primary, size: .large, fillsWidth: true))
            .keyboardShortcut(.defaultAction)
            .accessibilityIdentifier(recap.buttonIdentifier)
        }
    }

    @ViewBuilder
    private func lead(_ lead: TutorialRecap.Lead) -> some View {
        switch lead {
        case .keys(let keys):
            let shape = RoundedRectangle(cornerRadius: PlainpostTokens.Radius.keycap, style: .continuous)
            Text(keys)
                .font(PlainpostTokens.Typography.headline).fontDesign(.rounded)
                .frame(minWidth: Self.keyMinWidth, minHeight: Self.keyMinHeight)
                .padding(.horizontal, PlainpostTokens.Spacing.xs)
                .background(shape.fill(PlainpostTokens.Palette.keycapFill))
                .overlay(shape.stroke(PlainpostTokens.Palette.warmPanelStroke, lineWidth: 0.5))
        case .symbol(let name):
            Image(systemName: name)
                .font(PlainpostTokens.Typography.body)
                .foregroundStyle(PlainpostTokens.Palette.accent)
                .frame(minWidth: Self.keyMinWidth)
                .accessibilityHidden(true)
        }
    }
}

#if os(macOS)
extension TutorialRecapCard {
    /// The keyboard tour's recap card over the mail.
    init(rows: [TutorialCoach.RecapRow], getStarted: @escaping () -> Void) {
        self.init(recap: .keyboard(rows.map { (keys: $0.keys, title: $0.title) }), action: getStarted)
    }
}
#endif

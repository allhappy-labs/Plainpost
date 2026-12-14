import SwiftUI

/// The turn-on flow's one card with its four steps (spec §6.5): "Signing in" → "Setting up
/// Plainpost Sync" → "Connecting your accounts" → "Ready". A step that is done has a check, the
/// current one a spinner in the accent colour, and the ones still to come are dim.
struct PlainpostSyncProgressCard: View {
    enum RowState: Equatable { case done, current, pending }

    let stage: PlainpostSyncStage

    /// Ready is the last step: once there, every step is done.
    static func state(of index: Int, at stage: PlainpostSyncStage) -> RowState {
        if stage == .ready || index < stage.rawValue { return .done }
        return index == stage.rawValue ? .current : .pending
    }

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            ForEach(Array(PlainpostSyncCopy.stages.enumerated()), id: \.offset) { index, title in
                let state = Self.state(of: index, at: stage)
                row(title, state: state)
                    .accessibilityElement(children: .combine)
                    // VoiceOver hears which step is underway (no extra words: the selected trait).
                    .accessibilityAddTraits(state == .current ? .isSelected : [])
                    .accessibilityIdentifier("plainpost-sync.stage.\(index)")
            }
        }
        .padding(PlainpostTokens.Spacing.m + PlainpostTokens.Spacing.xxs)
        .frame(maxWidth: .infinity, alignment: .leading)
        .plainpostSurface(.inset, radius: PlainpostTokens.Radius.card)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("plainpost-sync.progress")
    }

    @ViewBuilder
    private func row(_ title: String, state: RowState) -> some View {
        HStack(spacing: PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs) {
            Group {
                switch state {
                case .done:
                    Image(systemName: "checkmark.circle.fill").foregroundStyle(PlainpostTokens.Palette.accent)
                case .current:
                    ProgressView().controlSize(.small)
                case .pending:
                    Image(systemName: "circle").foregroundStyle(.tertiary)
                }
            }
            // One column for the check, the spinner and the circle.
            .frame(width: 18, height: 18)
            .accessibilityHidden(true)
            Text(title)
                .fontWeight(state == .current ? .semibold : .regular)
                .foregroundStyle(state == .current ? AnyShapeStyle(PlainpostTokens.Palette.accent) : state == .pending ? AnyShapeStyle(.tertiary) : AnyShapeStyle(.primary))
        }
    }
}

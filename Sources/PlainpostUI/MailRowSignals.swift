import SwiftUI
import PlainpostCore

// The row signals (high priority, needs action) every mail list row shows.

struct SmartInboxSignal: Equatable, Sendable {
    let systemImage: String
    let accessibilityLabel: String
    let visibleText: String? = nil
    let pointSize: CGFloat = 11
    let verticalPadding: CGFloat = 0
}

struct SmartInboxSignalSet: Equatable, Sendable {
    let items: [SmartInboxSignal]

    init(priority: SmartPriority, requiresAction: Bool) {
        var items: [SmartInboxSignal] = []
        if priority == .high {
            items.append(
                SmartInboxSignal(
                    systemImage: "exclamationmark.circle.fill",
                    accessibilityLabel: "High priority"
                )
            )
        }
        if requiresAction {
            items.append(
                SmartInboxSignal(
                    systemImage: "arrowshape.turn.up.left.circle.fill",
                    accessibilityLabel: "Needs action"
                )
            )
        }
        self.items = items
    }
}


enum SmartInboxSignalLayoutPresentation {
    static let spacing: CGFloat = 2

    static func reservedWidth(itemCount: Int) -> CGFloat {
        guard itemCount > 0 else { return 0 }
        return CGFloat(itemCount * 11) + CGFloat(itemCount - 1) * spacing
    }
}


struct SmartInboxSignalIcons: View {
    let signals: SmartInboxSignalSet
    let selected: Bool

    var body: some View {
        HStack(spacing: SmartInboxSignalLayoutPresentation.spacing) {
            ForEach(Array(signals.items.enumerated()), id: \.offset) { _, signal in
                Image(systemName: signal.systemImage)
                    .font(PlainpostTokens.Typography.glyph(signal.pointSize, weight: .semibold))
                    .foregroundStyle(signalColor(signal))
                    .frame(width: signal.pointSize, height: signal.pointSize)
                    .padding(.vertical, signal.verticalPadding)
                    .help(signal.accessibilityLabel)
                    .accessibilityLabel(Text(signal.accessibilityLabel))
            }
        }
        .frame(
            width: SmartInboxSignalLayoutPresentation.reservedWidth(itemCount: signals.items.count),
            height: 11
        )
        .fixedSize()
    }

    private func signalColor(_ signal: SmartInboxSignal) -> Color {
        let foreground = MailboxRowForegroundPresentation.resolve(
            selected: selected
        )
        guard foreground.preservesSemanticSignalColors else {
            return .white.opacity(0.78)
        }
        return signal.accessibilityLabel == "High priority"
            ? PlainpostTokens.Palette.statusWarning.opacity(0.82)
            : PlainpostTokens.Palette.accent.opacity(0.88)
    }
}

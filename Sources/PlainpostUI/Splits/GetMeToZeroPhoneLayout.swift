#if os(iOS)
import SwiftUI

/// Get Me To Zero on the phone: the count as the sheet's headline, the age as a segmented
/// control, the two Keep switches in one grouped card, then "Get me to zero" and "Do this later".
struct GetMeToZeroPhoneLayout: View {
    @ObservedObject var model: GetMeToZeroModel
    let dismiss: () -> Void
    /// The last count shown, kept (dimmed) while a new one is counted so the number doesn't blink.
    @State private var shownCount: Int?

    var body: some View {
        VStack(spacing: 24) {
            hero
            ageControl
            keepCard
            buttons
        }
        .padding(.horizontal, 20)
        .padding(.top, 28)
        .padding(.bottom, 12)
        .frame(maxWidth: .infinity)
        .onChange(of: model.conversationCount, initial: true) { _, count in
            if let count { withAnimation(.snappy) { shownCount = count } }
        }
    }

    // MARK: Hero

    private var isCounting: Bool { model.conversationCount == nil && !model.readFailed }

    private var hero: some View {
        VStack(spacing: 6) {
            Text("Get Me To Zero")
                .font(.subheadline.weight(.semibold))
                .foregroundStyle(.secondary)
                .textCase(.uppercase)
                .tracking(0.6)
            Text(shownCount.map { $0.formatted() } ?? "–")
                .font(PlainpostTokens.Typography.glyph(64, weight: .bold, design: .rounded))  // illustration
                .monospacedDigit()
                .contentTransition(.numericText(value: Double(shownCount ?? 0)))
                .foregroundStyle(model.readFailed ? AnyShapeStyle(.tertiary) : AnyShapeStyle(.primary))
                .opacity(isCounting ? 0.35 : 1)
                .animation(.easeInOut(duration: 0.2), value: isCounting)
                .lineLimit(1)
                .minimumScaleFactor(0.5)
                .accessibilityHidden(true)
            Text(caption)
                .font(.callout)
                .foregroundStyle(model.readFailed ? AnyShapeStyle(PlainpostTokens.Palette.statusError) : AnyShapeStyle(.secondary))
                .multilineTextAlignment(.center)
                // The full sentence for VoiceOver ("194 conversations will be marked Done.").
                .accessibilityLabel(model.summary)
                .accessibilityIdentifier("getMeToZero.summary")
        }
        .frame(maxWidth: .infinity)
    }

    /// The words under the number: the summary without its count.
    private var caption: String {
        if model.readFailed { return "Couldn't count your mail" }
        switch model.conversationCount {
        case nil: return "Counting…"
        case 0: return "Nothing older to mark Done"
        case 1: return "conversation will be marked Done"
        default: return "conversations will be marked Done"
        }
    }

    // MARK: Age

    private var ageControl: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text("Older than")
                .font(.footnote.weight(.semibold))
                .foregroundStyle(.secondary)
                .padding(.leading, 4)
            Picker(GetMeToZeroAge.sentenceLead, selection: $model.options.age) {
                ForEach(GetMeToZeroAge.allCases) { age in
                    Text(age.shortTitle).tag(age)
                }
            }
            .pickerStyle(.segmented)
            .controlSize(.large)
            .accessibilityIdentifier("getMeToZero.age")
        }
    }

    // MARK: Keep

    private var keepCard: some View {
        VStack(spacing: 0) {
            keepRow(
                "Keep unread", detail: "Leave mail you haven't read yet",
                systemImage: "envelope.badge.fill", tint: .blue,
                isOn: $model.options.keepUnread, id: "getMeToZero.keepUnread"
            )
            Divider().padding(.leading, 60)
            keepRow(
                "Keep starred", detail: "Leave mail you've starred",
                systemImage: "star.fill", tint: .orange,
                isOn: $model.options.keepStarred, id: "getMeToZero.keepStarred"
            )
        }
        .background(Color(uiColor: .secondarySystemGroupedBackground), in: .rect(cornerRadius: PlainpostTokens.Radius.sheet, style: .continuous))
    }

    private func keepRow(
        _ title: String, detail: String, systemImage: String, tint: Color, isOn: Binding<Bool>, id: String
    ) -> some View {
        Toggle(isOn: isOn) {
            HStack(spacing: 12) {
                IconTile(symbol: systemImage, tint: tint, size: .large, style: .filled)
                VStack(alignment: .leading, spacing: 2) {
                    Text(title)
                    Text(detail)
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                }
            }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 10)
        .accessibilityIdentifier(id)
    }

    // MARK: Buttons

    private var buttons: some View {
        VStack(spacing: 4) {
            Button {
                Task {
                    if await model.confirm() { dismiss() }
                }
            } label: {
                ZStack {
                    Text("Get me to zero").opacity(model.isConfirming ? 0 : 1)
                    if model.isConfirming { ProgressView().tint(.white) }
                }
            }
            .buttonStyle(.plainpost(.primary, size: .large, shape: .capsule, fillsWidth: true))
            .disabled(!model.canConfirm)
            .sensoryFeedback(.success, trigger: model.isConfirming) { wasConfirming, isConfirming in
                wasConfirming == false && isConfirming
            }
            .accessibilityIdentifier("getMeToZero.confirm")

            Button("Do this later", role: .cancel, action: dismiss)
                .font(.body.weight(.medium))
                .frame(maxWidth: .infinity, minHeight: 44)
                .contentShape(.rect)
                .accessibilityIdentifier("getMeToZero.cancel")
        }
    }
}

extension GetMeToZeroAge {
    /// The age on the phone's segmented control.
    var shortTitle: String {
        switch self {
        case .oneWeek: "1 week"
        case .twoWeeks: "2 weeks"
        case .oneMonth: "1 month"
        case .threeMonths: "3 months"
        }
    }
}

/// The phone's Get Me To Zero sheet, sized to fit its content.
struct GetMeToZeroFittedSheet: View {
    @ObservedObject var model: GetMeToZeroModel
    let dismiss: () -> Void
    @State private var height: CGFloat = 520

    var body: some View {
        GetMeToZeroSheet(model: model, dismiss: dismiss)
            .fixedSize(horizontal: false, vertical: true)
            .onGeometryChange(for: CGFloat.self, of: { $0.size.height }) { height = $0 }
            .frame(maxHeight: .infinity, alignment: .top)
            .presentationDetents([.height(height)])
            .presentationDragIndicator(.visible)
            .presentationCornerRadius(PlainpostTokens.Radius.sheet)
            // Opaque, so the list behind doesn't show through the count.
            .presentationBackground(Color(uiColor: .systemGroupedBackground))
    }
}
#endif

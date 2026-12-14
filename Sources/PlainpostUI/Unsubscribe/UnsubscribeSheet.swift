import SwiftUI

/// The confirmation before any unsubscribe: the sender, how Plainpost will unsubscribe, and
/// "Also mark their existing mail Done" (ticked by default). On iPhone a bottom sheet as tall
/// as its content: a centred header, the toggle in a grouped card, then Unsubscribe and Cancel
/// stacked full width. The Mac keeps a compact dialog with the buttons on the right.
struct UnsubscribeSheet: View {
    @ObservedObject var controller: UnsubscribeController
    let model: UnsubscribeSheetModel
    @State private var markExistingDone = true
    #if os(iOS)
    @State private var contentHeight: CGFloat = 360
    #endif

    /// The unsubscribe is running: a spinner, and nothing else to press.
    private var isWorking: Bool { controller.sheet?.isWorking == true }

    var body: some View {
        content
            .accessibilityIdentifier("unsubscribe.sheet")
            .interactiveDismissDisabled(isWorking)
            .onAppear { markExistingDone = model.markExistingDone }
    }

    #if os(iOS)
    private var content: some View {
        ScrollView {
            VStack(spacing: 24) {
                VStack(spacing: 10) {
                    Image(systemName: "envelope.badge.minus")
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxl, weight: .medium))
                        .foregroundStyle(PlainpostTokens.Palette.accent)
                        .frame(width: 60, height: 60)
                        .background(PlainpostTokens.Palette.selectionFill, in: Circle())
                        .padding(.bottom, 4)
                        .accessibilityHidden(true)
                    title
                        .multilineTextAlignment(.center)
                    method
                        .font(.subheadline)
                        .multilineTextAlignment(.center)
                }
                .frame(maxWidth: .infinity)

                markExistingToggle
                    .padding(.horizontal, 16)
                    .frame(minHeight: 52)
                    .background(PlainpostTokens.Palette.groupedCardFill, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous))

                VStack(spacing: 8) {
                    Button(action: confirm) {
                        ZStack {
                            Text("Unsubscribe").opacity(isWorking ? 0 : 1)
                            if isWorking { progress.tint(.white) }
                        }
                        .font(.body.weight(.semibold))
                        .frame(maxWidth: .infinity, minHeight: 36)
                    }
                    .buttonStyle(.plainpost(.primary, size: .large, shape: .capsule))
                    .keyboardShortcut(.defaultAction)
                    .accessibilityIdentifier("unsubscribe.confirm")
                    Button(role: .cancel) { controller.cancel() } label: {
                        Text("Cancel")
                            .font(.body.weight(.medium))
                            .frame(maxWidth: .infinity, minHeight: 36)
                    }
                    .buttonStyle(.borderless)
                    .controlSize(.large)
                    .keyboardShortcut(.cancelAction)
                    .accessibilityIdentifier("unsubscribe.cancel")
                }
                .disabled(isWorking)
            }
            .padding(.horizontal, PlainpostTokens.Metrics.pageMargin)
            .padding(.top, 32)
            .padding(.bottom, 12)
            .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { contentHeight = $0 }
        }
        .scrollBounceBehavior(.basedOnSize)
        .presentationDetents([.height(contentHeight)])
        .presentationDragIndicator(.hidden)
        .presentationCornerRadius(28)
        .presentationBackground(PlainpostTokens.Palette.groupedBackground)
    }
    #else
    private var content: some View {
        VStack(alignment: .leading, spacing: 16) {
            title
            method
            markExistingToggle
                .toggleStyle(.checkbox)
            HStack {
                if isWorking { progress }
                Spacer()
                Button("Cancel", role: .cancel) { controller.cancel() }
                    .keyboardShortcut(.cancelAction)
                    .accessibilityIdentifier("unsubscribe.cancel")
                Button("Unsubscribe", action: confirm)
                    .keyboardShortcut(.defaultAction)
                    .buttonStyle(.plainpost(.primary))
                    .accessibilityIdentifier("unsubscribe.confirm")
            }
            .disabled(isWorking)
        }
        .padding(24)
        .frame(minWidth: 420)
    }
    #endif

    private var title: some View {
        Text(model.title)
            .font(PlainpostTokens.Typography.sheetTitle)
            .fixedSize(horizontal: false, vertical: true)
            .accessibilityAddTraits(.isHeader)
            .accessibilityIdentifier("unsubscribe.title")
    }

    private var method: some View {
        Text(model.methodLine)
            .foregroundStyle(.secondary)
            .fixedSize(horizontal: false, vertical: true)
            .accessibilityIdentifier("unsubscribe.method")
    }

    private var markExistingToggle: some View {
        Toggle(UnsubscribeSheetModel.markExistingTitle, isOn: $markExistingDone)
            .tint(PlainpostTokens.Palette.accent)
            .accessibilityIdentifier("unsubscribe.markExisting")
            .disabled(isWorking)
    }

    private var progress: some View {
        ProgressView()
            .controlSize(.small)
            .accessibilityLabel("Unsubscribing")
            .accessibilityIdentifier("unsubscribe.progress")
    }

    private func confirm() {
        let markExisting = markExistingDone
        Task { await controller.confirm(markExistingDone: markExisting) }
    }
}

/// The Unsubscribe sheet, as a modifier of its own so the root view's modifier chain stays
/// short enough to type-check.
struct UnsubscribePresenting: ViewModifier {
    @ObservedObject var controller: UnsubscribeController
    /// False leaves it to another host: on iPhone only the topmost sheet can present one.
    var isActive = true

    func body(content: Content) -> some View {
        content.sheet(item: Binding(
            get: { isActive ? controller.sheet : nil }, set: { controller.sheet = $0 }
        )) { model in
            UnsubscribeSheet(controller: controller, model: model)
        }
    }
}

#if DEBUG
import SwiftUI

/// The U5 kit in the gallery: the input bar in its states, the raised face, recipient chips
/// (rest, picked, invalid) and the compose status capsule in each kind.
struct DesignKitGalleryU5: View {
    @State private var prompt = ""
    @State private var typed = "Make it shorter"
    @FocusState private var promptFocused: Bool
    @FocusState private var typedFocused: Bool

    var body: some View {
        #if os(macOS)
        HStack(alignment: .top, spacing: PlainpostTokens.Spacing.xxl) {
            inputs.frame(width: 660, alignment: .leading)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) {
                chips
                status
            }
            .frame(width: 620, alignment: .leading)
        }
        #else
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) {
            inputs
            chips
            status
        }
        #endif
    }

    private var inputs: some View {
        U5GallerySection("Input bar · empty, typed, running, Keep/Undo") {
            InputBar {
                InputBarAction(kind: .dismiss(systemImage: "xmark"), label: "Hide AI")
            } content: {
                InputBarField(prompt: "Ask AI to write or change…", text: $prompt, focus: $promptFocused, onSubmit: {})
            } trailing: {
                InputBarAction(kind: .submit(systemImage: "checkmark"), label: "Ask AI", isEnabled: false)
            }
            InputBar {
                InputBarField(prompt: "Ask AI to write or change…", text: $typed, focus: $typedFocused,
                              leadingInset: InputBarMetrics.textInset - InputBarMetrics.actionInset, onSubmit: {})
            } trailing: {
                InputBarAction(kind: .submit(systemImage: "arrow.up"), label: "Send")
            }
            InputBar {
                Text("Writing…")
                    .font(PlainpostTokens.Typography.callout)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .padding(.leading, InputBarMetrics.textInset - InputBarMetrics.actionInset)
            } trailing: {
                InputBarAction(kind: .stop, label: "Stop")
            }
            InputBar {
                InputBarAction(kind: .dismiss(systemImage: "xmark"), label: "Undo")
            } content: {
                Text("Keep this suggestion?")
                    .font(PlainpostTokens.Typography.callout)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            } trailing: {
                InputBarAction(kind: .submit(systemImage: "checkmark"), label: "Keep")
            }
            HStack(spacing: PlainpostTokens.Spacing.m) {
                Text("Raised face")
                    .font(PlainpostTokens.Typography.callout)
                    .padding(.horizontal, PlainpostTokens.Spacing.l)
                    .frame(height: InputBarMetrics.minHeight)
                    .plainpostSurface(.raised)
                Button {} label: { Image(systemName: "xmark") }
                    .buttonStyle(.plainpostIcon(.glass, diameter: PlainpostTokens.Metrics.headerButton))
            }
        }
    }

    private var chips: some View {
        U5GallerySection("Recipient chips · rest, picked, invalid") {
            ChipTokenField(
                tokens: [
                    ChipToken(id: "maria", title: "Maria Chen", value: "maria@example.com"),
                    ChipToken(id: "tom", title: "Tom Ito", value: "tom@example.com", isSelected: true),
                    ChipToken(id: "nobody", title: "nobody", value: "nobody", isValid: false),
                ],
                text: "", placeholder: "", accessibilityLabel: "To recipients",
                events: ChipTokenFieldEvents(changed: { _ in }, submit: {}, edit: { _ in }, remove: { _ in })
            )
            .padding(PlainpostTokens.Spacing.s)
            .plainpostSurface(.inset)
        }
    }

    private var status: some View {
        U5GallerySection("Compose status · by kind") {
            ComposerToolbarStatusCapsule(isWorking: true, message: "Saving draft…")
            ComposerToolbarStatusCapsule(isWorking: false, message: "Draft saved", kind: .info)
            ComposerToolbarStatusCapsule(isWorking: false, message: "A send is already pending", kind: .warning)
            ComposerToolbarStatusCapsule(isWorking: false, message: "Draft could not be saved. Try again.", kind: .error)
            ComposeStatusLine(kind: .error, message: "Message could not be sent. Try again.")
            ComposeStatusLine(kind: .neutral, message: "Sending in 5s")
        }
    }
}

private struct U5GallerySection<Content: View>: View {
    let title: String
    @ViewBuilder let content: () -> Content

    init(_ title: String, @ViewBuilder content: @escaping () -> Content) {
        self.title = title
        self.content = content
    }

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            SectionHeader(title.uppercased())
            content()
        }
    }
}
#endif

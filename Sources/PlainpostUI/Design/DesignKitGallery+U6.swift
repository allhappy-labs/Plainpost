#if DEBUG
import SwiftUI

/// The U6 kit in the gallery: text fields in every style and state, and the token field.
struct DesignKitGalleryU6: View {
    @State private var name = "Maria Chen"
    @State private var empty = ""
    @State private var password = "secret"
    @State private var host = "imap.example.com"
    @State private var tokens: [ChipToken] = [
        ChipToken(id: "maria@example.com", title: "Maria Chen", value: "maria@example.com"),
        ChipToken(id: "tom@example.com", title: "tom@example.com", value: "tom@example.com"),
        ChipToken(id: "nobody", title: "nobody", value: "nobody", isValid: false),
    ]
    @State private var typed = ""

    var body: some View {
        #if os(macOS)
        HStack(alignment: .top, spacing: PlainpostTokens.Spacing.xxl) {
            fields.frame(width: 660, alignment: .leading)
            tokenField.frame(width: 620, alignment: .leading)
        }
        #else
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) {
            fields
            tokenField
        }
        #endif
    }

    private var fields: some View {
        U6GallerySection("Text fields · style × state") {
            PlainpostTextField("Email", text: $empty, prompt: "you@example.com", kind: .email, size: .large)
            PlainpostTextField("Incoming server", text: $host, kind: .host, showsTitle: true)
            PlainpostTextField("Password", text: $password, kind: .password, isInvalid: true)
            PlainpostTextField("Disabled", text: $name).disabled(true)
            PlainpostTextField("Add title", text: $empty, prompt: "Add title", style: .plain)
            HStack(spacing: PlainpostTokens.Spacing.m) {
                swatch("rest", .look(style: .boxed))
                swatch("focused", .look(style: .boxed, isFocused: true))
                swatch("invalid", .look(style: .boxed, isInvalid: true))
            }
        }
    }

    private var tokenField: some View {
        U6GallerySection("Token field") {
            ChipTokenField(
                tokens: tokens, text: typed, placeholder: "Add guests", accessibilityLabel: "Guests",
                events: ChipTokenFieldEvents(
                    changed: { typed = $0 },
                    submit: {
                        let value = typed.trimmingCharacters(in: .whitespaces)
                        guard !value.isEmpty else { return }
                        tokens.append(ChipToken(id: value, title: value, value: value, isValid: value.contains("@")))
                        typed = ""
                    },
                    deleteBackward: { if !tokens.isEmpty { tokens.removeLast() } },
                    edit: { token in
                        tokens.removeAll { $0 == token }
                        typed = token.value
                    },
                    remove: { token in tokens.removeAll { $0 == token } }
                )
            )
            .padding(PlainpostTokens.Spacing.s)
            .plainpostSurface(.inset)
        }
    }

    private func swatch(_ title: String, _ look: PlainpostTextFieldLook) -> some View {
        let shape = RoundedRectangle(cornerRadius: look.radius, style: .continuous)
        return Text(title)
            .font(PlainpostTokens.Typography.caption)
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            .padding(.horizontal, PlainpostTokens.Spacing.s)
            .frame(height: PlainpostTokens.Metrics.hitTarget)
            .background(shape.fill(look.fill ?? .clear))
            .overlay(shape.strokeBorder(look.stroke ?? .clear, lineWidth: look.strokeWidth))
    }
}

private struct U6GallerySection<Content: View>: View {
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

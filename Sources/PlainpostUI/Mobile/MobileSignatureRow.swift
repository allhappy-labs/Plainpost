#if os(iOS)
import PlainpostCore
import SwiftUI

/// One line over compose's bottom row: the signature that goes out under the message, not
/// editable here. ‹ › move through None and every signature; the menu lists them. With no
/// signatures there is no row: Settings › Signatures makes them.
struct MobileSignatureRow: View {
    @Bindable var composer: ComposerViewModel
    @ObservedObject var library: SignaturesViewModel

    var body: some View {
        if composer.signatureIsInMessage {
            Text(ComposeSignatureText.inMessage)
                .font(.footnote)
                .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                .frame(maxWidth: .infinity, minHeight: 36, alignment: .leading)
                .padding(.horizontal, PlainpostTokens.Metrics.pageMargin)
                .accessibilityIdentifier("compose.signature.in-message")
        } else if !library.signatures.isEmpty {
            HStack(spacing: 4) {
                content.frame(maxWidth: .infinity, alignment: .leading)
                controls
            }
            .padding(.leading, PlainpostTokens.Metrics.pageMargin)
            .padding(.trailing, PlainpostTokens.Metrics.pageMargin - 10)
        }
    }

    @ViewBuilder private var content: some View {
        if let signature = library.signature(id: composer.signatureID) {
            HStack(spacing: 6) {
                Image(systemName: "signature")
                    .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                    .accessibilityHidden(true)
                Text(signature.name)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                Text(ComposeSignatureText.firstLine(of: signature))
                    .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
            }
            .font(.footnote)
            .lineLimit(1)
            .accessibilityElement(children: .combine)
            .accessibilityLabel("Signature: \(signature.name)")
            .accessibilityIdentifier("compose.signature.preview")
        } else {
            Text("No signature")
                .font(.footnote)
                .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                .accessibilityIdentifier("compose.signature.none")
        }
    }

    private var controls: some View {
        HStack(spacing: 0) {
            Button { composer.cycleSignature(by: -1) } label: { icon("chevron.left") }
                .accessibilityLabel("Previous signature")
                .accessibilityIdentifier("compose.signature.previous")
            Button { composer.cycleSignature(by: 1) } label: { icon("chevron.right") }
                .accessibilityLabel("Next signature")
                .accessibilityIdentifier("compose.signature.next")
            MobileSignaturePickerMenu(
                signatures: library.signatures.map { MobileSignatureOption(id: $0.id, name: $0.name) },
                choose: { composer.chooseSignature($0) }
            )
            .equatable()
        }
        .buttonStyle(.plain)
        .font(.footnote.weight(.medium))
        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
    }

    private func icon(_ name: String) -> some View {
        Image(systemName: name)
            .frame(width: 40, height: 36)
            .contentShape(Rectangle())
    }
}

private struct MobileSignatureOption: Equatable, Identifiable {
    let id: String
    let name: String
}

/// Isolated signature picker menu: equatable on available signature names/IDs so composer
/// keystrokes and autosaves don't rebuild an open signature `Menu`.
private struct MobileSignaturePickerMenu: View, Equatable {
    let signatures: [MobileSignatureOption]
    let choose: (String?) -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.signatures == rhs.signatures
    }

    var body: some View {
        Menu {
            Button("None") { choose(nil) }
            ForEach(signatures) { signature in
                Button(signature.name) { choose(signature.id) }
            }
        } label: {
            Image(systemName: "ellipsis")
                .frame(width: 40, height: 36)
                .contentShape(Rectangle())
        }
        .accessibilityLabel("Choose a signature")
        .accessibilityIdentifier("compose.signature.menu")
    }
}

/// What both signature rows say.
enum ComposeSignatureText {
    static let inMessage = "Signature is in the message"

    /// The signature's first line of text, for a one-line preview.
    static func firstLine(of signature: MailSignature) -> String {
        MarkdownEmailRenderer.plainText(from: signature.bodyMarkdown)
            .split(whereSeparator: \.isNewline).first.map(String.init) ?? ""
    }
}
#endif

import PlainpostCore
import SwiftUI

/// Right after the body's text: the chosen signature as it will go out, then one quiet line,
/// "Signature: Work ⌄ · Quoted text ⌄" (`ComposeMetaLine`). The signature opens a menu of the
/// library; Quoted text discloses the quote with its one control, leave it out or put it back.
/// The iPad overlay draws it whole, after the body, and leaves the signature out. The Mac keeps
/// only the signature's text after the body (`.signaturePreview`); its choices sit in the
/// footer's ⋯ menu (`ComposeOverflowEntry`), whose Show Quoted Text opens `.quote` in a popover.
struct ComposeMetaLineView: View {
    enum Part: Equatable {
        /// The signature's text, then the controls, then an open quote.
        case all
        /// The chosen signature's text alone.
        case signaturePreview
        /// The quoted message with its one control, Leave out or Include (the Mac's ⋯ popover).
        case quote
    }

    @Bindable var composer: ComposerViewModel
    /// The signature library, where this composer offers a signature choice.
    var library: SignaturesViewModel? = nil
    var part: Part = .all

    var body: some View {
        if let library {
            ObservingLibrary(composer: composer, library: library, part: part)
        } else {
            ComposeMetaLineContent(composer: composer, signatures: nil, part: part)
        }
    }

    /// Follows the library, so a signature made in Settings shows up here at once.
    private struct ObservingLibrary: View {
        @Bindable var composer: ComposerViewModel
        @ObservedObject var library: SignaturesViewModel
        let part: Part

        var body: some View {
            ComposeMetaLineContent(composer: composer, signatures: library.signatures, part: part)
        }
    }
}

private struct ComposeMetaLineContent: View {
    @Bindable var composer: ComposerViewModel
    /// The signatures to choose from; nil leaves the signature out.
    let signatures: [MailSignature]?
    let part: ComposeMetaLineView.Part
    #if os(macOS)
    @Environment(\.openSettings) private var openSettingsWindow
    #endif
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @State private var showsQuote = false

    /// A long signature shows its first lines, so it never pushes Send away; it goes out whole.
    private static let signatureMaxLines = 4
    private static let quoteMaxHeight: CGFloat = 160

    private var line: ComposeMetaLine {
        ComposeMetaLine(composer: composer, library: signatures)
    }

    var body: some View {
        let line = line
        switch part {
        case .all:
            if !line.isEmpty {
                VStack(alignment: .leading, spacing: 6) {
                    if let preview = line.signaturePreview { signaturePreview(preview) }
                    controls(line)
                        .frame(maxWidth: .infinity, minHeight: 20, alignment: .leading)
                    if showsQuote, let quote = line.quote { quotePreview(quote, toggleTitle: line.quoteToggleTitle ?? "") }
                }
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("compose.meta")
            }
        case .signaturePreview:
            if let preview = line.signaturePreview { signaturePreview(preview) }
        case .quote:
            if let quote = line.quote {
                quotePreview(quote, toggleTitle: line.quoteToggleTitle ?? "")
                    .accessibilityElement(children: .contain)
                    .accessibilityIdentifier("compose.quote.preview")
            }
        }
    }

    private func controls(_ line: ComposeMetaLine) -> some View {
        HStack(spacing: 6) {
            signature(line)
            if line.signatureTitle != nil, line.quoteTitle != nil {
                Text("·").foregroundStyle(PlainpostTokens.Palette.tertiaryText).accessibilityHidden(true)
            }
            quote(line)
        }
        .font(PlainpostTokens.Typography.footnote)
        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
    }

    // MARK: Signature

    @ViewBuilder
    private func signature(_ line: ComposeMetaLine) -> some View {
        if let title = line.signatureTitle {
            switch line.signature {
            case .inMessage:
                Text(title)
                    .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                    .accessibilityIdentifier("compose.signature.in-message")
            case .add:
                Button(title, action: editSignatures)
                    .buttonStyle(.plainpost(.quiet, size: .inline))
                    .accessibilityIdentifier("compose.signature.add")
            default:
                signatureMenu(title)
            }
        }
    }

    private func signatureMenu(_ title: String) -> some View {
        Menu {
            Picker("Signature", selection: Binding(get: { composer.signatureID }, set: { composer.chooseSignature($0) })) {
                Text("None").tag(String?.none)
                ForEach(signatures ?? []) { signature in
                    Text(signature.name).tag(Optional(signature.id))
                }
            }
            .pickerStyle(.inline)
            .labelsHidden()
            #if os(macOS)
            Divider()
            Button("Edit Signatures…", action: editSignatures)
            #endif
        } label: {
            ComposeMetaDisclosureLabel(title: title, isOpen: false)
        }
        .menuStyle(.button)
        .buttonStyle(.plain)
        .menuIndicator(.hidden)
        .fixedSize()
        .plainpostQuietControl()
        .help("Choose a signature")
        .accessibilityLabel("Signature")
        .accessibilityValue(title)
        .accessibilityIdentifier("compose.signature.menu")
    }

    private func signaturePreview(_ markdown: String) -> some View {
        Text(AISummaryMarkdown.attributedString(from: markdown))
            .font(PlainpostTokens.Typography.callout)
            .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
            .lineLimit(Self.signatureMaxLines)
            .fixedSize(horizontal: false, vertical: true)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityIdentifier("compose.signature.preview")
    }

    /// The Settings window on Signatures: the one window that moves.
    private func editSignatures() {
        #if os(macOS)
        SettingsSectionRequests.shared.request(.signatures)
        openSettingsWindow()
        #endif
    }

    // MARK: Quote

    @ViewBuilder
    private func quote(_ line: ComposeMetaLine) -> some View {
        if let title = line.quoteTitle {
            Button {
                withAnimation(reduceMotion ? nil : .easeOut(duration: 0.15)) { showsQuote.toggle() }
            } label: {
                ComposeMetaDisclosureLabel(title: title, isOpen: showsQuote)
                    .opacity(line.quote?.isIncluded == false ? 0.7 : 1)
            }
            .buttonStyle(.plainpost(.quiet, size: .inline))
            .help(showsQuote ? "Hide the quoted message" : "Show the quoted message")
            .accessibilityLabel(line.quoteAccessibilityLabel ?? title)
            .accessibilityValue(line.quoteAccessibilityValue ?? "")
            .accessibilityHint(showsQuote ? "Hides it" : "Shows it, and whether it goes out")
            .accessibilityIdentifier("compose.quote")
        }
    }

    private func quotePreview(_ quote: ComposeMetaLine.Quote, toggleTitle: String) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            ScrollView {
                Text(composer.replyContext?.quotedBody ?? "")
                    .font(PlainpostTokens.Typography.callout)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .textSelection(.enabled)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
            .frame(maxHeight: Self.quoteMaxHeight)
            .fixedSize(horizontal: false, vertical: true)
            .padding(.leading, 10)
            .overlay(alignment: .leading) {
                Rectangle().fill(PlainpostTokens.Palette.hairline).frame(width: 2)
            }
            .opacity(quote.isIncluded ? 1 : 0.5)
            Button(toggleTitle) { composer.includesQuotedHistory.toggle() }
                .buttonStyle(.plainpost(.quiet, size: .inline))
                .font(PlainpostTokens.Typography.footnote)
                .accessibilityIdentifier("compose.quote.include")
        }
        .transition(.opacity)
    }
}

/// "Quoted text ⌄": the words, then a small chevron that turns while open.
private struct ComposeMetaDisclosureLabel: View {
    let title: String
    let isOpen: Bool

    var body: some View {
        HStack(spacing: 3) {
            Text(title).lineLimit(1)
            Image(systemName: "chevron.down")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs, weight: .semibold))
                .rotationEffect(.degrees(isOpen ? 180 : 0))
        }
        .contentShape(Rectangle())
    }
}


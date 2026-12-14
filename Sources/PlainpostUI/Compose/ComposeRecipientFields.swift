import PlainpostCore
import SwiftUI

/// The Mac composer's (and the iPad overlay's) address block, as a form on the compose surface with
/// an inset 1 px hairline under each row. Every row starts on compose's one left edge (the body's
/// and Send's): To, Cc, Bcc and From as short secondary labels in a narrow column
/// (`PlainpostTokens.Metrics.composeFormLabelWidth`, just "From" wide) with their values straight after, as the
/// reply card's "Draft to Priya" line reads; Subject is a field of its own whose placeholder says
/// "Subject" (r10 panel, all three: a "Subject" label with nothing after it read as no input, and
/// a 64 pt label column put the values on a second edge the body didn't share). An empty To shows
/// "Name or email" (40% primary), so it can't be read as a second label. To shows "Cc Bcc" at the end of its row while it is edited;
/// Cc and Bcc once asked for (or once they hold someone); From when there's more than one
/// account; then Subject.
/// Return walks To → Cc → Bcc → Subject → the body, as Tab does.
struct ComposeRecipientFields: View {
    @Bindable var composer: ComposerViewModel
    @ObservedObject var suggestions: RecipientSuggestionProvider
    let focus: FocusState<ComposeField?>.Binding
    @Binding var showsCc: Bool
    @Binding var showsBcc: Bool
    /// ⇧⌘F, or a click on From: the account list is open.
    @Binding var choosesFrom: Bool
    /// Return or Tab from Subject: the host moves focus into the body.
    let focusBody: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            recipientField(.to, text: $composer.to, field: .to) {
                if focus.wrappedValue == .to, !isShowingCc || !isShowingBcc {
                    ComposeCcBccButtons(
                        showsCcButton: !isShowingCc, showsBccButton: !isShowingBcc,
                        showCc: {
                            showsCc = true
                            focus.wrappedValue = .cc
                        },
                        showBcc: {
                            showsBcc = true
                            focus.wrappedValue = .bcc
                        }
                    )
                }
            }
            if isShowingCc {
                recipientField(.cc, text: $composer.cc, field: .cc) { EmptyView() }
            }
            if isShowingBcc {
                recipientField(.bcc, text: $composer.bcc, field: .bcc) { EmptyView() }
            }
            ComposeFromRow(composer: composer, choosesFrom: $choosesFrom)
            // Subject is its own field on the left edge, its name the placeholder (r10 panel).
            subjectField
                .composeFormRow()
        }
    }

    /// Between a label's column and its value.
    static let labelSpacing: CGFloat = 6

    private var subjectField: some View {
            TextField("", text: $composer.subject,
                      prompt: Text(ComposeRecipientFields.subjectLabel).foregroundStyle(PlainpostTokens.Palette.placeholderText))
                .textFieldStyle(.plain)
                .font(PlainpostTokens.Typography.body)
                .focused(focus, equals: .subject)
                .onSubmit(focusBody)
                .frame(minHeight: 24)
                .accessibilityLabel("Subject")
                .accessibilityIdentifier("compose.subject")
    }

    static let subjectLabel = "Subject"
    /// What an empty To says it takes.
    static let toPlaceholder = "Name or email"

    private var isShowingCc: Bool { showsCc || !composer.cc.isEmpty }
    private var isShowingBcc: Bool { showsBcc || !composer.bcc.isEmpty }

    private func recipientField<Accessory: View>(
        _ kind: RecipientFieldKind,
        text: Binding<String>,
        field: ComposeField,
        @ViewBuilder accessory: @escaping () -> Accessory
    ) -> some View {
        RecipientTokenField(
            kind: kind,
            text: text,
            suggestions: suggestions,
            focus: focus,
            field: field,
            onReturn: { advance(from: field) },
            moveTargets: RecipientFieldKind.allCases.filter { $0 != kind },
            move: { token, target in move(token, from: kind, to: target) },
            labelWidth: PlainpostTokens.Metrics.composeFormLabelWidth,
            placeholder: kind == .to ? Self.toPlaceholder : nil,
            accessory: accessory
        )
        .composeFormRow()
        // The row with the keys draws over the rows after it, so its floating suggestions do.
        .zIndex(focus.wrappedValue == field ? 1 : 0)
    }

    private func advance(from field: ComposeField) {
        let next = field.next(showsCcBcc: isShowingCc || isShowingBcc)
        switch next {
        case .body:
            focus.wrappedValue = nil
            focusBody()
        case .cc where !isShowingCc:
            focus.wrappedValue = isShowingBcc ? .bcc : .subject
        case .bcc where !isShowingBcc:
            focus.wrappedValue = .subject
        default:
            focus.wrappedValue = next
        }
    }

    private func move(_ token: RecipientToken, from source: RecipientFieldKind, to destination: RecipientFieldKind) {
        let moved = RecipientTokenModel.move(token.id, from: text(of: source), to: text(of: destination))
        setText(moved.source, of: source)
        setText(moved.destination, of: destination)
        if destination == .cc { showsCc = true }
        if destination == .bcc { showsBcc = true }
    }

    private func text(of kind: RecipientFieldKind) -> String {
        switch kind {
        case .to: composer.to
        case .cc: composer.cc
        case .bcc: composer.bcc
        }
    }

    private func setText(_ text: String, of kind: RecipientFieldKind) {
        switch kind {
        case .to: composer.to = text
        case .cc: composer.cc = text
        case .bcc: composer.bcc = text
        }
    }
}

/// "Cc Bcc" at the end of the To row while To is being edited: small quiet buttons that light
/// up under the pointer, so they can't pass for a placeholder.
private struct ComposeCcBccButtons: View {
    let showsCcButton: Bool
    let showsBccButton: Bool
    let showCc: () -> Void
    let showBcc: () -> Void

    var body: some View {
        HStack(spacing: 2) {
            if showsCcButton {
                Button("Cc", action: showCc)
                    .help("Add Cc (⇧⌘C)")
                    .accessibilityLabel("Show Cc recipient field")
                    .accessibilityIdentifier("compose.show-cc")
            }
            if showsBccButton {
                Button("Bcc", action: showBcc)
                    .help("Add Bcc (⇧⌘B)")
                    .accessibilityLabel("Show Bcc recipient field")
                    .accessibilityIdentifier("compose.show-bcc")
            }
        }
        .buttonStyle(.plainpost(.quiet, size: .small))
    }
}

/// From, on a row of its own: "from o@example.com ⌄", a choice when there is more than one
/// account, the fixed address of a reply, or why a reply can't send. Nothing with one account.
private struct ComposeFromRow: View {
    let composer: ComposerViewModel
    @Binding var choosesFrom: Bool

    private var hasRow: Bool {
        composer.fromAccounts.count > 1 || composer.fixedFromAddress != nil
            || composer.sendBlockedReason == ComposerViewModel.missingFromAccountReason
    }

    var body: some View {
        if hasRow {
            HStack(alignment: .firstTextBaseline, spacing: ComposeRecipientFields.labelSpacing) {
                ComposeFormLabel(text: "From")
                content
                    .font(PlainpostTokens.Typography.body)
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
            .composeFormRow()
        }
    }

    @ViewBuilder
    private var content: some View {
            if composer.fromAccounts.count > 1 {
                let current = composer.fromAccounts.first { $0.id == composer.fromAccountID }?.email.rawValue ?? ""
                Button { choosesFrom.toggle() } label: {
                    HStack(alignment: .firstTextBaseline, spacing: 4) {
                        // The address leads the baseline, so it sits on the label's (r10: the
                        // avatar's letter set it 2 pt low); the avatar hangs before it.
                        Text(current).lineLimit(1).truncationMode(.middle)
                            .modifier(ComposeFromAvatarLead(address: current))
                        Image(systemName: "chevron.down").imageScale(.small).foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                    }
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .help("Change From (⇧⌘F)")
                .accessibilityLabel("From")
                .accessibilityValue(current)
                .accessibilityIdentifier("compose.from-picker")
                .popover(isPresented: $choosesFrom, arrowEdge: .bottom) {
                    ComposeFromChooser(composer: composer) { choosesFrom = false }
                }
            } else if let address = composer.fixedFromAddress {
                Text(address)
                    .lineLimit(1)
                    .truncationMode(.middle)
                    .accessibilityIdentifier("compose.from-address")
                    .modifier(ComposeFromAvatarLead(address: address))
            } else if composer.sendBlockedReason == ComposerViewModel.missingFromAccountReason {
                Text(ComposerViewModel.missingFromAccountReason)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .lineLimit(2)
                    .accessibilityIdentifier("compose.from-unavailable")
            }
    }
}

/// The From account's small avatar, so the row carries whose mail this is at a glance.
private struct ComposeFromAvatar: View {
    let address: String

    var body: some View {
        // The contact column's pale tint in this address's own hue, as the reader shows it.
        MailSenderAvatar(sender: address, displayName: nil, size: PlainpostTokens.Metrics.composeFromAvatarSize, style: .tinted)
            .accessibilityHidden(true)
    }
}

/// The From account's avatar before its address, on the address's baseline: the avatar's own
/// letter no longer sets the row's baseline (r10: the value sat 2 pt under its label); its
/// centre sits on the 13 pt text's x-height middle.
private struct ComposeFromAvatarLead: ViewModifier {
    let address: String

    func body(content: Content) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 6) {
            ComposeFromAvatar(address: address)
                .alignmentGuide(.firstTextBaseline) { $0[VerticalAlignment.center] + 4 }
            content
        }
    }
}

/// The From row's label, in the label column as To's is (To, Cc and Bcc draw their own).
private struct ComposeFormLabel: View {
    let text: String

    var body: some View {
        Text(text)
            .font(PlainpostTokens.Typography.callout)
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            .lineLimit(1)
            .frame(width: PlainpostTokens.Metrics.composeFormLabelWidth, alignment: .leading)
            .accessibilityHidden(true)
    }
}

private extension View {
    /// One row of the header form: the page margin, room to breathe, an inset 1 px hairline under it.
    func composeFormRow() -> some View {
        modifier(ComposeFormRow())
    }
}

/// The accounts a new message can go out from; choosing one closes the list.
struct ComposeFromChooser: View {
    let composer: ComposerViewModel
    let done: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            Text("Send From").font(.caption.weight(.semibold)).foregroundStyle(.secondary).padding(.horizontal, 8)
            ForEach(composer.fromAccounts, id: \.id) { account in
                Button {
                    composer.selectFromAccount(account.id)
                    done()
                } label: {
                    HStack {
                        Text(account.email.rawValue)
                        Spacer(minLength: 12)
                        if account.id == composer.fromAccountID { Image(systemName: "checkmark") }
                    }
                    .padding(.horizontal, 8)
                    .frame(minHeight: 26)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityIdentifier("compose.from.\(account.email.rawValue)")
            }
        }
        .padding(8)
        .frame(minWidth: 240)
    }
}

private struct ComposeFormRow: ViewModifier {
    @Environment(\.displayScale) private var displayScale
    /// The host's text column (the Mac reader's card stack), else compose's margin.
    @Environment(\.composeTextLeading) private var textLeading

    func body(content: Content) -> some View {
        let leading = textLeading ?? PlainpostTokens.Metrics.pageMargin
        content
            .frame(maxWidth: .infinity, minHeight: PlainpostTokens.Metrics.composeFormRowContentHeight, alignment: .leading)
            .padding(.vertical, PlainpostTokens.Metrics.composeFormRowVerticalPadding)
            .padding(.leading, leading)
            .padding(.trailing, PlainpostTokens.Metrics.pageMargin)
            .overlay(alignment: .bottom) {
                Rectangle()
                    .fill(PlainpostTokens.Palette.hairline)
                    .frame(height: 1 / max(displayScale, 1))
                    .padding(.leading, leading)
                    .padding(.trailing, PlainpostTokens.Metrics.pageMargin)
            }
    }
}

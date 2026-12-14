import SwiftUI

/// A To, Cc or Bcc field on iPhone and Mac, over the kit's `ChipTokenField`. Away from the
/// field it is one quiet line in secondary: "to Maria Chen, Tom Ito & 2 others". In it, the
/// names are chips, an address that can't be sent to in red; a tap selects one (the selection
/// fill) and shows its ✕, and ⌫ with nothing typed removes the selected one or the last. The
/// people matching what's typed are listed below (↑ ↓ and Tab on the Mac). Return or a comma
/// accepts the highlighted match; a pasted list becomes a name each. A name's context menu (a
/// long-press on iPhone) moves it to another field or removes it. `accessory` sits at the end
/// of the row (the To row's cc bcc).
struct RecipientTokenField<Field: Hashable, Accessory: View>: View {
    let kind: RecipientFieldKind
    @Binding var text: String
    @ObservedObject var suggestions: RecipientSuggestionProvider
    /// The host's focus, shared so Return can move it to the next field.
    let focus: FocusState<Field?>.Binding
    let field: Field
    /// Return, after the typed address became a name: the host moves to the next field.
    var onReturn: () -> Void = {}
    /// The other fields a name can move to, and the move itself (the host edits both texts).
    var moveTargets: [RecipientFieldKind] = []
    var move: (RecipientToken, RecipientFieldKind) -> Void = { _, _ in }
    /// The "To" before the names; a reply's ↩ ▾ stands in for it on iPhone.
    var showsLabel = true
    /// The label column's width, so a form's labels line up (the Mac's To, Cc, Bcc, From,
    /// Subject); nil sizes the label to its text.
    var labelWidth: CGFloat? = nil
    /// Shown at 40% primary while the field holds no one and nothing is typed ("Recipients").
    var placeholder: String? = nil
    /// The suggestions float over what's under the row (a compose window) instead of pushing it down.
    @Environment(\.composeFloatsSuggestions) private var floatsSuggestions
    @ViewBuilder var accessory: () -> Accessory

    @State private var model = RecipientTokenModel(text: "")
    /// Names chosen from suggestions, kept across the composer resetting the text.
    @State private var names: [String: String] = [:]
    @State private var hasPreparedContacts = false
    /// Which suggestion the keys are on.
    @State private var cursor = CalendarGuestSuggestionCursor()
    /// The row's height, so floating suggestions start under it.
    @State private var rowHeight: CGFloat = 0
    /// When ⌫ last removed a name.
    @State private var lastBackspace: Date?

    /// The floating dropdown's widest: a long name and address with its hint fit on a line.
    static var floatingWidth: CGFloat { 440 }

    /// Names shown while the field isn't focused, before "& N others".
    static var collapsedLimit: Int { 2 }

    private var isFocused: Bool { focus.wrappedValue == field }

    private var matches: [RecipientSuggestion] {
        guard isFocused, !model.fragment.trimmingCharacters(in: .whitespaces).isEmpty else { return [] }
        return suggestions.suggestions(matching: model.fragment, excluding: model.excluded, limit: 5)
    }

    #if os(iOS)
    /// The iPhone reads like Superhuman's: "To" then the names, at the same size, in or out of the field.
    private var labelFont: Font { PlainpostTokens.Typography.body }
    private var collapsedFont: Font { PlainpostTokens.Typography.body.weight(.medium) }
    private var collapsedColor: Color { PlainpostTokens.Palette.primaryText }
    #else
    /// The Mac's header reads as a form: "To", "Cc", "Bcc" in a label column at one size.
    private var labelFont: Font { PlainpostTokens.Typography.callout }
    private var collapsedFont: Font { PlainpostTokens.Typography.callout }
    private var collapsedColor: Color { PlainpostTokens.Palette.secondaryText }
    #endif

    var body: some View {
        HStack(alignment: .top, spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
            if showsLabel {
                Text(kind.title)
                    .font(labelFont)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .frame(width: labelWidth, alignment: .leading)
                    .frame(minHeight: Self.lineHeight)
                    // The label is part of the field, as in Apple Mail.
                    .onTapGesture { focus.wrappedValue = field }
                    .accessibilityHidden(true)
            }
            ChipTokenField(
                tokens: chips,
                text: model.fragment,
                placeholder: placeholder ?? "",
                accessibilityLabel: "\(kind.title) recipients",
                tap: .select,
                chipAccessibility: chipAccessibility,
                chipMenu: { chip in
                    AnyView(nameMenu(model.tokens.first { $0.id == chip.id } ?? RecipientToken(address: chip.value, name: nil)))
                },
                hostFocus: ChipTokenHostFocus(isFocused: isFocused, focus: { focus.wrappedValue = field }),
                hostEntry: {
                    TextField("", text: ChipTokenSentinel.binding(
                        text: { model.fragment }, lastBackspace: $lastBackspace, events: events
                    ))
                    .chipTokenEntry(kind: .email, accessibilityLabel: "\(kind.title) recipients", submit: events.submit,
                                    move: events.move, accept: events.accept)
                    .focused(focus, equals: field)
                },
                summary: AnyView(collapsedNames),
                events: events
            ) {
                if !floatsSuggestions, !matches.isEmpty {
                    RecipientSuggestionList(suggestions: matches, choose: choose, highlighted: cursor.index)
                }
            }
            accessory()
                .frame(minHeight: Self.lineHeight)
        }
        // A window's suggestions float under the row, over From, Subject and the body, so the
        // form never grows past the window and pushes To under the title bar.
        .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { rowHeight = $0 }
        .overlay(alignment: .topLeading) {
            if floatsSuggestions, !matches.isEmpty {
                // A dropdown: as wide as a name and an address need, not the whole row, its
                // highlighted row inset in the panel.
                RecipientSuggestionList(suggestions: matches, choose: choose, highlighted: cursor.index, isFloating: true)
                    .padding(PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
                    .frame(maxWidth: Self.floatingWidth)
                    .plainpostSurface(.overlay)
                    .padding(.leading, showsLabel ? (labelWidth ?? 0) : 0)
                    .offset(y: rowHeight + PlainpostTokens.Spacing.xs)
            }
        }
        .onAppear { model = .prefilled(text) }
        .onChange(of: text) { _, newValue in
            if newValue != model.text { model = .prefilled(newValue) }
        }
        .onChange(of: isFocused) { _, focused in
            #if os(macOS)
            if focused { Task { @MainActor in ChipTokenSentinel.placeCaretAtEnd() } }
            #endif
            guard focused else {
                // Leaving the field turns a typed address into a name.
                if model.fragment.contains("@") { update { $0.submit() } }
                return
            }
            guard !hasPreparedContacts else { return }
            hasPreparedContacts = true
            Task { await suggestions.prepareContactsIfNeeded() }
        }
    }

    /// The line the label and the accessory sit on: the token field's.
    private static var lineHeight: CGFloat { ChipTokenMetrics.entryMinHeight }

    /// The names as chips, each with the best name known for it.
    private var chips: [ChipToken] {
        model.tokens.map { token in
            ChipToken(id: token.id, title: withName(token).displayName, value: token.address,
                      isValid: token.isValid, isSelected: model.selected == token.id)
        }
    }

    private var chipAccessibility: ChipTokenAccessibility {
        ChipTokenAccessibility(
            identifier: { [kind] in "compose.token.\(kind.rawValue).\($0.value)" },
            removeIdentifier: { [kind] in "compose.token-remove.\(kind.rawValue).\($0.value)" },
            label: { $0.isValid ? $0.value : "\($0.value), not a valid address" },
            value: { chip in withName(RecipientToken(address: chip.value, name: nil)).name ?? "" },
            hint: { $0.isSelected ? "Selected. Remove is next to it." : "Selects this recipient" }
        )
    }

    private var events: ChipTokenFieldEvents {
        ChipTokenFieldEvents(
            changed: { typed in
                cursor = .init()
                update { $0.setFragment(typed, accepting: topSuggestion) }
            },
            submit: {
                if cursor.index > 0, let chosen = matches[safe: cursor.index] {
                    choose(chosen)
                } else {
                    update { $0.submit(accepting: topSuggestion) }
                }
                onReturn()
            },
            accept: {
                guard let chosen = matches[safe: cursor.index] else { return false }
                choose(chosen)
                return true
            },
            move: { offset in
                cursor.move(by: offset, count: matches.count)
                return !matches.isEmpty
            },
            deleteBackward: { update { $0.deleteBackward() } },
            edit: { chip in model.toggleSelection(chip.id) },
            remove: { chip in update { $0.remove(chip.id) } }
        )
    }

    // MARK: Away from the field

    /// "Maria Chen, Tom Ito & 2 others": each name its own button (a tap edits the field with it
    /// selected), the rest one "& N others".
    @ViewBuilder
    private var collapsedNames: some View {
        let shown = Array(model.tokens.prefix(Self.collapsedLimit))
        let hidden = model.tokens.count - shown.count
        ForEach(Array(shown.enumerated()), id: \.element.id) { index, token in
            let separator: String = {
                if index == shown.count - 1 { return hidden > 0 ? " & " : "" }
                return hidden == 0 && index == shown.count - 2 ? " & " : ", "
            }()
            Button {
                focus.wrappedValue = field
                if model.selected != token.id { model.toggleSelection(token.id) }
            } label: {
                (Text(Self.short(withName(token).displayName))
                    .foregroundStyle(token.isValid ? collapsedColor : PlainpostTokens.Palette.statusError)
                    + Text(separator).foregroundStyle(collapsedColor))
                    .font(collapsedFont)
                    .lineLimit(1)
                    .fixedSize(horizontal: true, vertical: false)
                    .frame(minHeight: Self.lineHeight)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .tokenAccessibility(token, name: withName(token).name, kind: kind, isSelected: false)
            .contextMenu { nameMenu(token) }
        }
        if hidden > 0 {
            Button { focus.wrappedValue = field } label: {
                Text(hidden == 1 ? "1 other" : "\(hidden) others")
                    .font(collapsedFont)
                    .foregroundStyle(collapsedColor)
                    .lineLimit(1)
                    .fixedSize()
                    .frame(minHeight: Self.lineHeight)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel("\(hidden) more")
            .accessibilityIdentifier("compose.token-more.\(kind.rawValue)")
        }
    }

    /// A name short enough to share the one line with the others.
    static func short(_ name: String) -> String {
        name.count > 24 ? String(name.prefix(22)) + "…" : name
    }

    @ViewBuilder
    private func nameMenu(_ token: RecipientToken) -> some View {
        Text(token.address)
        ForEach(moveTargets, id: \.self) { target in
            Button("Move to \(target.title)", systemImage: "arrow.right.circle") { move(withName(token), target) }
                .accessibilityIdentifier("compose.token-move.\(target.rawValue)")
        }
        Button("Edit", systemImage: "pencil") {
            update { $0.edit(token.id) }
            focus.wrappedValue = field
        }
        Button("Remove", systemImage: "xmark", role: .destructive) { update { $0.remove(token.id) } }
    }

    /// The token with the best name known for it: its own, one picked here, then the app's.
    private func withName(_ token: RecipientToken) -> RecipientToken {
        if token.name != nil { return token }
        let name = names[token.id] ?? suggestions.knownNames(for: token.address).first
        return RecipientToken(address: token.address, name: name)
    }

    /// The top match for `typed`, for a comma or Return to accept.
    private func topSuggestion(_ typed: String) -> (address: String, name: String?)? {
        suggestions.suggestions(matching: typed, excluding: model.excluded, limit: 1).first
            .map { ($0.address, $0.name) }
    }

    private func choose(_ suggestion: RecipientSuggestion) {
        cursor = .init()
        if let name = suggestion.name { names[suggestion.id] = name }
        update { $0.commit(suggestion.address, name: suggestion.name) }
    }

    /// Applies `change` and writes the result back to the composer, once and only when it moved.
    private func update(_ change: (inout RecipientTokenModel) -> Void) {
        var next = model
        change(&next)
        for token in next.tokens where token.name != nil { names[token.id] = token.name }
        model = next
        if text != next.text { text = next.text }
    }
}

extension RecipientTokenField where Accessory == EmptyView {
    init(
        kind: RecipientFieldKind,
        text: Binding<String>,
        suggestions: RecipientSuggestionProvider,
        focus: FocusState<Field?>.Binding,
        field: Field,
        onReturn: @escaping () -> Void = {},
        moveTargets: [RecipientFieldKind] = [],
        move: @escaping (RecipientToken, RecipientFieldKind) -> Void = { _, _ in }
    ) {
        self.init(
            kind: kind, text: text, suggestions: suggestions, focus: focus, field: field,
            onReturn: onReturn, moveTargets: moveTargets, move: move, accessory: { EmptyView() }
        )
    }
}

private extension View {
    func tokenAccessibility(_ token: RecipientToken, name: String?, kind: RecipientFieldKind, isSelected: Bool) -> some View {
        self
            .accessibilityLabel(token.isValid ? token.address : "\(token.address), not a valid address")
            .accessibilityValue(name ?? "")
            .accessibilityHint(isSelected ? "Selected. Remove is next to it." : "Selects this recipient")
            .accessibilityAddTraits(isSelected ? .isSelected : [])
            .accessibilityIdentifier("compose.token.\(kind.rawValue).\(token.address)")
    }
}

private extension Array {
    subscript(safe index: Int) -> Element? { indices.contains(index) ? self[index] : nil }
}

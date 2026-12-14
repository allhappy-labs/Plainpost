import SwiftUI

/// A field's prompt. iPhone: the field's own placeholder. Mac: the kit draws it over the empty
/// box itself (`FormPromptOverlay`), since the AppKit field drew its placeholder in primary text
/// on dark, where it read as a typed value.
enum FormPrompt {
    static func text(_ prompt: String?) -> Text? {
        #if os(macOS)
        // Empty, not nil: without a prompt the AppKit field shows its title as the placeholder.
        Text("")
        #else
        prompt.map { Text($0) }
        #endif
    }
}

#if os(macOS)
/// The Mac's prompt over an empty field, in the placeholder grey.
private struct FormPromptOverlay: ViewModifier {
    let prompt: String?
    let isEmpty: Bool

    func body(content: Content) -> some View {
        content.overlay(alignment: .topLeading) {
            if isEmpty, let prompt {
                Text(prompt)
                    .font(PlainpostTokens.Typography.body)
                    .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                    .lineLimit(1)
                    .allowsHitTesting(false)
                    .accessibilityHidden(true)
            }
        }
    }
}
#endif

/// A value a field offers in its suggestions menu: what it types (`id`), its name, a note.
struct FormSuggestion: Identifiable, Equatable {
    let id: String
    let title: String
    var note: String?

    init(id: String, title: String, note: String? = nil) {
        self.id = id
        self.title = title
        self.note = note
    }
}

/// The kit's labelled text field, one row of a `FormSection`.
///
/// - Mac: System Settings' row: the title leading and the field trailing, always boxed
///   (`FormFieldLook`: a subtle fill and a hairline, the accent edge while it has the cursor, red
///   when wrong), `FormMetrics.macFieldWidth` wide so the boxes of a section line up. A
///   multi-line field (`lines:`) goes under its title at the row's full width.
/// - iPhone: the title in the section's value column (`FormLabelColumn`), the value after it,
///   bare, as Contacts' edit form; a multi-line field goes under its title.
///
/// `kind` picks the keyboard, the autofill type and the secure field. `suggestions` adds a
/// chevron menu after the value; picking one types it and calls `onSubmit`. `onSubmit` runs on
/// Return; `onEndEditing` when the field loses the cursor.
struct FormTextField: View {
    let title: String
    var subtitle: String?
    @Binding var text: String
    var prompt: String?
    var kind: PlainpostFieldKind
    var lines: ClosedRange<Int>?
    var suggestions: [FormSuggestion]
    var isInvalid: Bool
    var focus: FocusState<Bool>.Binding?
    var identifier: String?
    var onSubmit: () -> Void
    var onEndEditing: (() -> Void)?
    /// The cursor and selection, for a caller that types at the cursor (a snippet's variables).
    var selection: Binding<TextSelection?>?
    @FocusState private var ownFocus: Bool
    @State private var columnID = UUID()
    @Environment(\.isEnabled) private var isEnabled
    @Environment(\.formLabelColumn) private var column
    @Environment(\.dynamicTypeSize) private var typeSize

    init(
        _ title: String, subtitle: String? = nil, text: Binding<String>, prompt: String? = nil,
        kind: PlainpostFieldKind = .text, lines: ClosedRange<Int>? = nil, suggestions: [FormSuggestion] = [],
        isInvalid: Bool = false, focus: FocusState<Bool>.Binding? = nil, identifier: String? = nil,
        onSubmit: @escaping () -> Void = {}, onEndEditing: (() -> Void)? = nil
    ) {
        self.title = title
        self.subtitle = subtitle
        _text = text
        self.prompt = prompt
        self.kind = kind
        self.lines = lines
        self.suggestions = suggestions
        self.isInvalid = isInvalid
        self.focus = focus
        self.identifier = identifier
        self.onSubmit = onSubmit
        self.onEndEditing = onEndEditing
    }

    /// A single-line field whose cursor and selection the caller reads and sets.
    init(
        _ title: String, text: Binding<String>, selection: Binding<TextSelection?>, prompt: String? = nil,
        kind: PlainpostFieldKind = .text, focus: FocusState<Bool>.Binding? = nil, identifier: String? = nil
    ) {
        self.init(title, text: text, prompt: prompt, kind: kind, focus: focus, identifier: identifier)
        self.selection = selection
    }

    private var focusBinding: FocusState<Bool>.Binding { focus ?? $ownFocus }
    private var isMultiline: Bool { lines != nil && !kind.isSecure }

    var body: some View {
        content
            .onChange(of: focusBinding.wrappedValue) { wasFocused, isFocused in
                if wasFocused, !isFocused { onEndEditing?() }
            }
    }

    @ViewBuilder private var content: some View {
        #if os(macOS)
        if isMultiline {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                FormRowLabel(title, subtitle: subtitle).accessibilityHidden(true)
                box.frame(maxWidth: .infinity)
            }
        } else {
            HStack(alignment: .center, spacing: FormMetrics.rowSpacing) {
                FormRowLabel(title, subtitle: subtitle)
                    .layoutPriority(1)
                    .accessibilityHidden(true)
                Spacer(minLength: 0)
                box.frame(minWidth: FormMetrics.macFieldMinWidth, idealWidth: FormMetrics.macFieldWidth,
                          maxWidth: FormMetrics.macFieldWidth)
            }
        }
        #else
        if isMultiline || typeSize.isAccessibilitySize {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                phoneLabel(measured: false)
                valueLine
            }
        } else {
            HStack(alignment: .firstTextBaseline, spacing: FormMetrics.phoneLabelSpacing) {
                phoneLabel(measured: true)
                valueLine
            }
        }
        #endif
    }

    // MARK: Mac

    #if os(macOS)
    private var box: some View {
        let look = FormFieldLook.look(chrome: .box, isFocused: focusBinding.wrappedValue, isInvalid: isInvalid, isEnabled: isEnabled)
        let shape = RoundedRectangle(cornerRadius: FormMetrics.fieldRadius, style: .continuous)
        return HStack(alignment: isMultiline ? .top : .center, spacing: PlainpostTokens.Spacing.xs) {
            field
                .frame(maxWidth: .infinity, alignment: .leading)
            if !suggestions.isEmpty { suggestionsMenu }
        }
        .padding(.horizontal, FormMetrics.macFieldInset)
        .padding(.vertical, isMultiline ? FormMetrics.multilineVerticalInset : 0)
        // A multi-line field reserves its least lines itself, so it keeps its height (and its
        // placeholder stays inside the box) when it takes the cursor.
        .frame(minHeight: isMultiline
            ? FormMetrics.multilineMinHeight(lines: lines?.lowerBound ?? 1, platform: .mac)
            : FormMetrics.macFieldHeight,
            alignment: isMultiline ? .topLeading : .leading)
        .background(shape.fill(look.fill ?? .clear))
        .overlay(shape.strokeBorder(look.stroke ?? .clear, lineWidth: look.strokeWidth).allowsHitTesting(false))
        .animation(.easeOut(duration: 0.12), value: focusBinding.wrappedValue)
    }
    #endif

    // MARK: iPhone

    #if os(iOS)
    private func phoneLabel(measured: Bool) -> some View {
        Text(title)
            .foregroundStyle(PlainpostTokens.Palette.primaryText)
            .lineLimit(2)
            .frame(width: measured ? column?.width : nil, alignment: .leading)
            .frame(minWidth: measured ? FormMetrics.phoneLabelMinWidth : nil, alignment: .leading)
            .background {
                if measured {
                    // The label's natural width, for the section's column.
                    Text(title).fixedSize().hidden()
                        .onGeometryChange(for: CGFloat.self, of: { $0.size.width }) { width in
                            column?.report(columnID, width: width)
                        }
                }
            }
            .onDisappear { column?.remove(columnID) }
            .accessibilityHidden(true)
    }

    private var valueLine: some View {
        let look = FormFieldLook.look(chrome: .bare, isFocused: focusBinding.wrappedValue, isInvalid: isInvalid, isEnabled: isEnabled)
        return HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.s) {
            field
                .foregroundStyle(look.text)
                .frame(maxWidth: .infinity, alignment: .leading)
            if !suggestions.isEmpty { suggestionsMenu }
        }
    }
    #endif

    // MARK: Shared

    @ViewBuilder private var field: some View {
        Group {
            if kind.isSecure {
                SecureField(title, text: $text, prompt: FormPrompt.text(prompt))
            } else if let lines {
                TextField(title, text: $text, prompt: FormPrompt.text(prompt), axis: .vertical)
                    .lineLimit(FormMetrics.fieldLines(lines))
            } else if let selection {
                TextField(title, text: $text, selection: selection, prompt: FormPrompt.text(prompt))
            } else {
                TextField(title, text: $text, prompt: FormPrompt.text(prompt))
            }
        }
        .textFieldStyle(.plain)
        .labelsHidden()
        .font(PlainpostTokens.Typography.body)
        #if os(macOS)
        .modifier(FormPromptOverlay(prompt: prompt, isEmpty: text.isEmpty))
        .accessibilityHint(prompt ?? "")
        #endif
        .plainpostFieldKind(kind)
        .focused(focusBinding)
        .onSubmit(onSubmit)
        .accessibilityLabel(title)
        .accessibilityIdentifier(identifier ?? "")
    }

    /// The suggestions: picking one types it and submits, so the row saves as on Return.
    private var suggestionsMenu: some View {
        let current = text.isEmpty ? (prompt ?? "") : text
        return Menu {
            ForEach(suggestions) { suggestion in
                Button {
                    text = suggestion.id
                    onSubmit()
                } label: {
                    if suggestion.id == current {
                        Label(suggestion.title, systemImage: "checkmark")
                    } else {
                        Text(suggestion.title)
                    }
                    if let note = suggestion.note { Text(note) }
                }
            }
        } label: {
            Image(systemName: "chevron.up.chevron.down")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs, weight: .semibold))
                .foregroundStyle(FormPlatform.current == .mac ? PlainpostTokens.Palette.secondaryText : PlainpostTokens.Palette.accent)
                .frame(width: 18, height: 18)
                .contentShape(Rectangle())
        }
        .menuStyle(.button)
        .buttonStyle(.borderless)
        .menuIndicator(.hidden)
        .fixedSize()
        .help("Suggestions")
        .accessibilityLabel("\(title) suggestions")
        .accessibilityIdentifier(identifier.map { "\($0)-suggestions" } ?? "")
    }
}

/// A long piece of prose (a writing style, a signature's text) under its title at the row's full
/// width: the Mac's scrolling text editor in the field box, `height` tall; the iPhone's growing
/// field, `lines` lines. The prompt shows while it's empty.
struct FormTextEditor: View {
    let title: String
    @Binding var text: String
    var prompt: String?
    var height: CGFloat
    var lines: ClosedRange<Int>
    var focus: FocusState<Bool>.Binding?
    var identifier: String?
    var onEndEditing: (() -> Void)?
    /// The cursor and selection, for a caller that types at the cursor (a snippet's variables).
    var selection: Binding<TextSelection?>?
    @FocusState private var ownFocus: Bool
    @Environment(\.isEnabled) private var isEnabled

    /// An editor whose cursor and selection the caller reads and sets.
    init(
        _ title: String, text: Binding<String>, selection: Binding<TextSelection?>, prompt: String? = nil,
        height: CGFloat = 160, lines: ClosedRange<Int> = 3...12, focus: FocusState<Bool>.Binding? = nil,
        identifier: String? = nil
    ) {
        self.init(title, text: text, prompt: prompt, height: height, lines: lines, focus: focus, identifier: identifier)
        self.selection = selection
    }

    init(
        _ title: String, text: Binding<String>, prompt: String? = nil, height: CGFloat = 160, lines: ClosedRange<Int> = 3...12,
        focus: FocusState<Bool>.Binding? = nil, identifier: String? = nil, onEndEditing: (() -> Void)? = nil
    ) {
        self.title = title
        _text = text
        self.prompt = prompt
        self.height = height
        self.lines = lines
        self.focus = focus
        self.identifier = identifier
        self.onEndEditing = onEndEditing
    }

    private var focusBinding: FocusState<Bool>.Binding { focus ?? $ownFocus }

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
            Text(title)
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
                .accessibilityHidden(true)
            editor
        }
        .onChange(of: focusBinding.wrappedValue) { wasFocused, isFocused in
            if wasFocused, !isFocused { onEndEditing?() }
        }
    }

    @ViewBuilder private var editor: some View {
        #if os(macOS)
        let look = FormFieldLook.look(chrome: .box, isFocused: focusBinding.wrappedValue, isEnabled: isEnabled)
        let shape = RoundedRectangle(cornerRadius: FormMetrics.fieldRadius, style: .continuous)
        macEditor
            .font(PlainpostTokens.Typography.body)
            .scrollContentBackground(.hidden)
            .focused(focusBinding)
            .padding(.horizontal, FormMetrics.macFieldInset - 5)
            .padding(.vertical, FormMetrics.multilineVerticalInset)
            .overlay(alignment: .topLeading) {
                if text.isEmpty, let prompt {
                    Text(prompt)
                        .font(PlainpostTokens.Typography.body)
                        .foregroundStyle(.tertiary)
                        .padding(.horizontal, FormMetrics.macFieldInset)
                        .padding(.vertical, FormMetrics.multilineVerticalInset)
                        .allowsHitTesting(false)
                        .accessibilityHidden(true)
                }
            }
            .frame(height: height)
            .background(shape.fill(look.fill ?? .clear))
            .overlay(shape.strokeBorder(look.stroke ?? .clear, lineWidth: look.strokeWidth).allowsHitTesting(false))
            .accessibilityLabel(title)
            .accessibilityIdentifier(identifier ?? "")
        #else
        phoneEditor
            .lineLimit(lines)
            .font(PlainpostTokens.Typography.body)
            .focused(focusBinding)
            .accessibilityLabel(title)
            .accessibilityIdentifier(identifier ?? "")
        #endif
    }
}

extension FormTextEditor {
    #if os(macOS)
    @ViewBuilder fileprivate var macEditor: some View {
        if let selection {
            TextEditor(text: $text, selection: selection)
        } else {
            TextEditor(text: $text)
        }
    }
    #else
    @ViewBuilder fileprivate var phoneEditor: some View {
        if let selection {
            TextField(title, text: $text, selection: selection, prompt: FormPrompt.text(prompt), axis: .vertical)
        } else {
            TextField(title, text: $text, prompt: FormPrompt.text(prompt), axis: .vertical)
        }
    }
    #endif
}

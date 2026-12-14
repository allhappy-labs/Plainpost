import SwiftUI

/// What a `FormCriterionRow` matches against: typed text, or one of a list (a label).
enum FormCriterionValue {
    case text(Binding<String>, prompt: String?)
    case choice(Binding<String>, options: [FormPickerOption<String>])
}

/// A `FormCriterionRow` with no operator menu (a split's filter: the field says it all).
enum FormNoOperator: Hashable {}

/// One condition of a rule or a filter: the field it looks at ("From"), how it matches ("is
/// domain", optional), the value, and a remove button. A row of a `FormSection`; the list's
/// "Add Condition" is a `FormButton` row after the last one.
/// - Mac: one line: the menus in primary text, the value boxed (`FormFieldLook`) in the rest of
///   the row, the red remove glyph trailing.
/// - iPhone: the menus in the accent with the remove glyph on the first line, the value, bare,
///   the full width under them.
struct FormCriterionRow<Field: Hashable, Operator: Hashable>: View {
    @Binding var field: Field
    let fields: [FormPickerOption<Field>]
    var match: Binding<Operator>?
    var operators: [FormPickerOption<Operator>]
    let value: FormCriterionValue
    var onRemove: (() -> Void)?
    var identifier: String?
    @FocusState private var isFocused: Bool
    @Environment(\.isEnabled) private var isEnabled

    init(
        field: Binding<Field>, fields: [FormPickerOption<Field>], match: Binding<Operator>,
        operators: [FormPickerOption<Operator>], value: FormCriterionValue, identifier: String? = nil,
        onRemove: (() -> Void)? = nil
    ) {
        _field = field
        self.fields = fields
        self.match = match
        self.operators = operators
        self.value = value
        self.identifier = identifier
        self.onRemove = onRemove
    }

    var body: some View {
        Group {
            #if os(macOS)
            HStack(spacing: PlainpostTokens.Spacing.s) {
                fieldMenu
                operatorMenu
                valueView
                removeButton
            }
            #else
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                HStack(spacing: PlainpostTokens.Spacing.s) {
                    fieldMenu
                    operatorMenu
                    Spacer(minLength: 0)
                    removeButton
                }
                valueView
            }
            #endif
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier(identifier ?? "")
    }

    private var fieldMenu: some View {
        menu("Field", selection: $field, options: fields)
    }

    @ViewBuilder private var operatorMenu: some View {
        if let match, !operators.isEmpty {
            menu("Match", selection: match, options: operators)
        }
    }

    private func menu<Value: Hashable>(
        _ title: String, selection: Binding<Value>, options: [FormPickerOption<Value>]
    ) -> some View {
        Picker(title, selection: selection) {
            ForEach(options) { Text($0.title).tag($0.value) }
        }
        .labelsHidden()
        .pickerStyle(.menu)
        .fixedSize()
        .tint(FormPlatform.current == .mac ? PlainpostTokens.Palette.primaryText : PlainpostTokens.Palette.accent)
    }

    @ViewBuilder private var valueView: some View {
        switch value {
        case let .text(text, prompt):
            textValue(text, prompt: prompt)
        case let .choice(selection, options):
            menu("Value", selection: selection, options: options)
            #if os(macOS)
            Spacer(minLength: 0)
            #endif
        }
    }

    private func textValue(_ text: Binding<String>, prompt: String?) -> some View {
        let look = FormFieldLook.look(isFocused: isFocused, isEnabled: isEnabled)
        let shape = RoundedRectangle(cornerRadius: FormMetrics.fieldRadius, style: .continuous)
        return TextField("Value", text: text, prompt: FormPrompt.text(prompt))
            .textFieldStyle(.plain)
            .labelsHidden()
            .font(PlainpostTokens.Typography.body)
            .autocorrectionDisabled()
            #if os(iOS)
            .textInputAutocapitalization(.never)
            .foregroundStyle(look.text)
            #endif
            .focused($isFocused)
            .accessibilityLabel("Value")
            #if os(macOS)
            .overlay(alignment: .leading) {
                if text.wrappedValue.isEmpty, let prompt {
                    Text(prompt)
                        .font(PlainpostTokens.Typography.body)
                        .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                        .lineLimit(1)
                        .allowsHitTesting(false)
                        .accessibilityHidden(true)
                }
            }
            .padding(.horizontal, FormMetrics.macFieldInset)
            .frame(minWidth: 120, maxWidth: .infinity, minHeight: FormMetrics.macFieldHeight, alignment: .leading)
            .background(shape.fill(look.fill ?? .clear))
            .overlay(shape.strokeBorder(look.stroke ?? .clear, lineWidth: look.strokeWidth).allowsHitTesting(false))
            #endif
    }

    @ViewBuilder private var removeButton: some View {
        if let onRemove {
            Button(action: onRemove) {
                Image(systemName: "minus.circle.fill")
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.m))
                    .foregroundStyle(isEnabled ? PlainpostTokens.Palette.statusError : PlainpostTokens.Palette.disabledLabel)
                    #if os(iOS)
                    .frame(minWidth: PlainpostTokens.Metrics.hitTarget, minHeight: PlainpostTokens.Metrics.hitTarget)
                    #endif
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .help("Remove Condition")
            .accessibilityLabel("Remove condition")
        }
    }
}

extension FormCriterionRow where Operator == FormNoOperator {
    /// A condition with no operator menu: the field and its value.
    init(
        field: Binding<Field>, fields: [FormPickerOption<Field>], value: FormCriterionValue, identifier: String? = nil,
        onRemove: (() -> Void)? = nil
    ) {
        _field = field
        self.fields = fields
        match = nil
        operators = []
        self.value = value
        self.identifier = identifier
        self.onRemove = onRemove
    }
}

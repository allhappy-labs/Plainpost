import SwiftUI

/// One choice of a `FormPicker`.
struct FormPickerOption<Value: Hashable>: Identifiable {
    let value: Value
    let title: String
    var subtitle: String?

    var id: Value { value }

    init(_ value: Value, _ title: String, subtitle: String? = nil) {
        self.value = value
        self.title = title
        self.subtitle = subtitle
    }
}

/// A choice in a form row, in one of three styles (`FormPickerStyle`):
/// - `menu`: the title leading and a pop-up trailing (Mac: the value in primary text beside its
///   chevrons; iPhone: the system's menu picker in the accent).
/// - `segmented`: Mac: the segments trailing in the row; iPhone: under the title, full width.
/// - `inline`: each option its own row with a checkmark on the chosen one (the title is the
///   section's, so the picker shows none).
struct FormPicker<Value: Hashable>: View {
    let title: String
    var subtitle: String?
    @Binding var selection: Value
    let options: [FormPickerOption<Value>]
    var style: FormPickerStyle
    var identifier: String?

    init(
        _ title: String, subtitle: String? = nil, selection: Binding<Value>, options: [FormPickerOption<Value>],
        style: FormPickerStyle = .menu, identifier: String? = nil
    ) {
        self.title = title
        self.subtitle = subtitle
        _selection = selection
        self.options = options
        self.style = style
        self.identifier = identifier
    }

    var body: some View {
        switch style {
        case .menu:
            #if os(macOS)
            FormRow(title, subtitle: subtitle) {
                picker.pickerStyle(.menu).fixedSize()
                    // The value is primary text, so blue stays for actions.
                    .tint(PlainpostTokens.Palette.primaryText)
            }
            .accessibilityIdentifier(identifier ?? "")
            #else
            Picker(selection: $selection) {
                ForEach(options) { Text($0.title).tag($0.value) }
            } label: {
                FormRowLabel(title, subtitle: subtitle)
            }
            .pickerStyle(.menu)
            .tint(PlainpostTokens.Palette.accent)
            .accessibilityIdentifier(identifier ?? "")
            #endif
        case .segmented:
            #if os(macOS)
            FormRow(title, subtitle: subtitle) {
                picker.pickerStyle(.segmented).fixedSize()
            }
            .accessibilityIdentifier(identifier ?? "")
            #else
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                FormRowLabel(title, subtitle: subtitle)
                picker.pickerStyle(.segmented)
            }
            .accessibilityIdentifier(identifier ?? "")
            #endif
        case .inline:
            ForEach(options) { option in
                Button {
                    selection = option.value
                } label: {
                    FormRow(option.title, subtitle: option.subtitle) {
                        Image(systemName: "checkmark")
                            .font(PlainpostTokens.Typography.body.weight(.semibold))
                            .foregroundStyle(PlainpostTokens.Palette.accent)
                            .opacity(option.value == selection ? 1 : 0)
                            .accessibilityHidden(true)
                    }
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityAddTraits(option.value == selection ? .isSelected : [])
                .accessibilityIdentifier(identifier.map { "\($0).\(option.title)" } ?? "")
            }
        }
    }

    private var picker: some View {
        Picker(title, selection: $selection) {
            ForEach(options) { Text($0.title).tag($0.value) }
        }
        .labelsHidden()
    }
}

extension FormPicker where Value: CaseIterable & Identifiable, Value.AllCases: RandomAccessCollection {
    /// Every case of `Value` as an option, titled by `title`.
    init(
        _ title: String, subtitle: String? = nil, selection: Binding<Value>, style: FormPickerStyle = .menu,
        identifier: String? = nil, optionTitle: (Value) -> String
    ) {
        self.init(title, subtitle: subtitle, selection: selection,
                  options: Value.allCases.map { FormPickerOption($0, optionTitle($0)) }, style: style, identifier: identifier)
    }
}

/// A row that looks like a menu picker but opens a chooser of its own (a searchable language
/// list in a popover): the title leading, the value and the chevrons trailing (Mac: a pop-up
/// button's face; iPhone: the accent value of a menu picker).
struct FormChooser<Chooser: View>: View {
    let title: String
    var subtitle: String?
    let value: String
    @Binding var isPresented: Bool
    var identifier: String?
    @ViewBuilder var chooser: () -> Chooser

    init(
        _ title: String, subtitle: String? = nil, value: String, isPresented: Binding<Bool>, identifier: String? = nil,
        @ViewBuilder chooser: @escaping () -> Chooser
    ) {
        self.title = title
        self.subtitle = subtitle
        self.value = value
        _isPresented = isPresented
        self.identifier = identifier
        self.chooser = chooser
    }

    var body: some View {
        FormRow(title, subtitle: subtitle) {
            Button { isPresented = true } label: {
                HStack(spacing: PlainpostTokens.Spacing.xs) {
                    Text(value)
                    Image(systemName: "chevron.up.chevron.down")
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs, weight: .semibold))
                        .accessibilityHidden(true)
                }
                #if os(iOS)
                .foregroundStyle(PlainpostTokens.Palette.accent)
                #endif
            }
            #if os(macOS)
            .buttonStyle(.bordered)
            .tint(PlainpostTokens.Palette.primaryText)
            #else
            .buttonStyle(.borderless)
            #endif
            .fixedSize()
            .popover(isPresented: $isPresented, arrowEdge: .bottom, content: chooser)
            .accessibilityLabel(title)
            .accessibilityValue(value)
            .accessibilityIdentifier(identifier ?? "")
        }
    }
}

/// A switch row: the label (and subtitle) leading, the switch trailing, on in the accent fill on
/// both apps. The Mac's is System Settings' small row switch everywhere (one size), with an edge
/// on its off track so it doesn't sink into the card.
struct FormToggle: View {
    let title: String
    var subtitle: String?
    @Binding var isOn: Bool
    var identifier: String?

    init(_ title: String, subtitle: String? = nil, isOn: Binding<Bool>, identifier: String? = nil) {
        self.title = title
        self.subtitle = subtitle
        _isOn = isOn
        self.identifier = identifier
    }

    var body: some View {
        #if os(macOS)
        FormRow(title, subtitle: subtitle) {
            Toggle(title, isOn: $isOn)
                .labelsHidden()
                .toggleStyle(.switch)
                .controlSize(.small)
                .tint(PlainpostTokens.Palette.accentFill)
                .modifier(SwitchOffTrackEdge(isOn: isOn))
                .accessibilityIdentifier(identifier ?? "")
        }
        #else
        Toggle(isOn: $isOn) {
            FormRowLabel(title, subtitle: subtitle)
        }
        .tint(PlainpostTokens.Palette.accentFill)
        .accessibilityIdentifier(identifier ?? "")
        #endif
    }
}

/// A number row: the label leading, then at the trailing edge the value and the stepper (the
/// Mac's arrows, the iPhone's − and +).
struct FormStepper: View {
    let title: String
    var subtitle: String?
    @Binding var value: Int
    let range: ClosedRange<Int>
    var step: Int
    var format: (Int) -> String
    var identifier: String?

    init(
        _ title: String, subtitle: String? = nil, value: Binding<Int>, in range: ClosedRange<Int>, step: Int = 1,
        identifier: String? = nil, format: @escaping (Int) -> String = { $0.formatted() }
    ) {
        self.title = title
        self.subtitle = subtitle
        _value = value
        self.range = range
        self.step = step
        self.format = format
        self.identifier = identifier
    }

    var body: some View {
        FormRow(title, subtitle: subtitle) {
            HStack(spacing: PlainpostTokens.Spacing.s) {
                Text(format(value))
                    .monospacedDigit()
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .accessibilityHidden(true)
                Stepper(title, value: $value, in: range, step: step)
                    .labelsHidden()
                    .accessibilityValue(format(value))
                    .accessibilityIdentifier(identifier ?? "")
            }
        }
    }
}

import SwiftUI

/// The app's one segmented control, as macOS draws one: a quiet grey track with the chosen
/// segment raised on it (white in light, #3A3A3D in dark, a soft shadow) and its title in the
/// primary colour; the others secondary grey, primary under the pointer. Never an accent fill:
/// a filled blue "Week" was the loudest thing on the calendar (all three r6 reviewers).
/// The calendar's Day/Week/Agenda, search's Conversations/Messages, the right panel's
/// Contact/Ask Mail, and Settings' and the event editor's pickers share it. iOS: the titled
/// form is the system's segmented picker, which already draws a neutral raised segment.
struct PlainpostSegmentedControl<Value: Hashable, Segment: View>: View {
    let options: [Value]
    @Binding var selection: Value
    var height: CGFloat = PlainpostSegmentedMetrics.height
    var isDisabled: (Value) -> Bool = { _ in false }
    var identifier: (Value) -> String? = { _ in nil }
    var help: (Value) -> String? = { _ in nil }
    let segment: (Value, Bool) -> Segment

    var body: some View {
        HStack(spacing: 0) {
            ForEach(options, id: \.self) { option in
                let selected = option == selection
                Button { selection = option } label: {
                    segment(option, selected)
                        .padding(.horizontal, PlainpostSegmentedMetrics.segmentHorizontalPadding)
                        .frame(maxHeight: .infinity)
                }
                .buttonStyle(PlainpostSegmentButtonStyle(isSelected: selected))
                .disabled(isDisabled(option))
                .help(help(option) ?? "")
                .accessibilityAddTraits(selected ? .isSelected : [])
                .modifier(OptionalAccessibilityIdentifier(identifier: identifier(option)))
            }
        }
        .plainpostSegmentTrack(height: height)
        .accessibilityElement(children: .contain)
    }
}

extension PlainpostSegmentedControl where Segment == PlainpostSegmentTitle {
    /// A segmented control of titles.
    init(
        options: [Value], selection: Binding<Value>, height: CGFloat = PlainpostSegmentedMetrics.height,
        title: @escaping (Value) -> String,
        isDisabled: @escaping (Value) -> Bool = { _ in false },
        identifier: @escaping (Value) -> String? = { _ in nil },
        help: @escaping (Value) -> String? = { _ in nil }
    ) {
        self.init(
            options: options, selection: selection, height: height, isDisabled: isDisabled,
            identifier: identifier, help: help,
            segment: { value, selected in PlainpostSegmentTitle(title: title(value), isSelected: selected) }
        )
    }
}

/// A segmented choice of titles in a shared view: the Mac's `PlainpostSegmentedControl`, the
/// system segmented picker on iOS.
struct PlainpostSegmentedPicker<Value: Hashable>: View {
    let label: String
    let options: [Value]
    @Binding var selection: Value
    let title: (Value) -> String
    var isDisabled: (Value) -> Bool = { _ in false }

    var body: some View {
        #if os(macOS)
        PlainpostSegmentedControl(
            options: options, selection: $selection, title: title, isDisabled: isDisabled
        )
        .fixedSize()
        .accessibilityLabel(label)
        #else
        Picker(label, selection: $selection) {
            ForEach(options, id: \.self) { option in
                Text(title(option)).tag(option).disabled(isDisabled(option))
            }
        }
        .pickerStyle(.segmented)
        #endif
    }
}

/// A segment's title: 12 pt, medium on the raised segment so it holds its place without colour.
struct PlainpostSegmentTitle: View {
    let title: String
    let isSelected: Bool

    var body: some View {
        Text(title)
            .font(.system(size: PlainpostSegmentedMetrics.titleSize, weight: isSelected ? .medium : .regular))
            .lineLimit(1)
    }
}

enum PlainpostSegmentedMetrics {
    /// The track's height in a header row (the calendar's, search's).
    static let height: CGFloat = 24
    /// The track's inset around the segments.
    static let inset: CGFloat = 2
    static let radius: CGFloat = 7
    static let titleSize: CGFloat = 12
    static let segmentHorizontalPadding: CGFloat = 10
}

extension View {
    /// The segmented control's quiet track: the segments inset 2 pt in a grey rounded field.
    func plainpostSegmentTrack(height: CGFloat? = nil) -> some View {
        padding(PlainpostSegmentedMetrics.inset)
            .frame(height: height)
            .background(
                RoundedRectangle(cornerRadius: PlainpostSegmentedMetrics.radius, style: .continuous)
                    .fill(PlainpostTokens.Palette.segmentTrack)
            )
    }
}

/// One segment: the chosen one raised (`segmentSelected` with a soft shadow) and primary, the
/// others secondary grey, primary under the pointer.
struct PlainpostSegmentButtonStyle: ButtonStyle {
    let isSelected: Bool

    func makeBody(configuration: Configuration) -> some View {
        Face(configuration: configuration, isSelected: isSelected)
    }

    private struct Face: View {
        let configuration: Configuration
        let isSelected: Bool
        @State private var isHovered = false
        @Environment(\.isEnabled) private var isEnabled

        var body: some View {
            let shape = RoundedRectangle(
                cornerRadius: PlainpostSegmentedMetrics.radius - PlainpostSegmentedMetrics.inset, style: .continuous
            )
            configuration.label
                .foregroundStyle(
                    !isEnabled ? PlainpostTokens.Palette.tertiaryText
                        : (isSelected || isHovered ? PlainpostTokens.Palette.primaryText : PlainpostTokens.Palette.secondaryText)
                )
                .background {
                    if isSelected {
                        shape
                            .fill(PlainpostTokens.Palette.segmentSelected)
                            .shadow(color: PlainpostTokens.Palette.segmentSelectedShadow, radius: 1, y: 0.5)
                    }
                }
                .contentShape(shape)
                .opacity(configuration.isPressed ? 0.8 : 1)
                .onHover { isHovered = $0 }
        }
    }
}

private struct OptionalAccessibilityIdentifier: ViewModifier {
    let identifier: String?

    func body(content: Content) -> some View {
        if let identifier {
            content.accessibilityIdentifier(identifier)
        } else {
            content
        }
    }
}

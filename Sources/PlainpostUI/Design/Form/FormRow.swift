import SwiftUI

/// A row's label: the title in primary text and, under it, an optional subtitle in caption
/// secondary that wraps rather than truncates.
struct FormRowLabel: View {
    let title: String
    var subtitle: String?

    init(_ title: String, subtitle: String? = nil) {
        self.title = title
        self.subtitle = subtitle
    }

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
            Text(title)
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
                .fixedSize(horizontal: false, vertical: true)
            if let subtitle, !subtitle.isEmpty {
                Text(subtitle)
                    .font(PlainpostTokens.Typography.caption)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .fixedSize(horizontal: false, vertical: true)
            }
        }
        .accessibilityElement(children: .combine)
    }
}

/// The base form row: an optional icon, the label (title and subtitle) leading, and whatever
/// `trailing` holds at the trailing edge. Every other row of the kit is built on this layout.
struct FormRow<Trailing: View>: View {
    let title: String
    var subtitle: String?
    var icon: String?
    var iconTint: Color
    /// A custom leading mark in place of `icon` (a provider's brand mark): `FormRow(_:subtitle:mark:trailing:)`.
    var mark: AnyView?
    @ViewBuilder var trailing: Trailing

    init(
        _ title: String, subtitle: String? = nil, icon: String? = nil,
        iconTint: Color = PlainpostTokens.Palette.accent, @ViewBuilder trailing: () -> Trailing
    ) {
        self.title = title
        self.subtitle = subtitle
        self.icon = icon
        self.iconTint = iconTint
        self.trailing = trailing()
    }

    var body: some View {
        HStack(alignment: .center, spacing: FormMetrics.rowSpacing) {
            HStack(alignment: .center, spacing: PlainpostTokens.Spacing.m) {
                if let mark {
                    mark
                } else if let icon {
                    IconTile(symbol: icon, tint: iconTint, size: FormPlatform.current == .mac ? .small : .regular)
                }
                FormRowLabel(title, subtitle: subtitle)
            }
            .layoutPriority(1)
            Spacer(minLength: 0)
            trailing
        }
    }
}

extension FormRow where Trailing == EmptyView {
    init(_ title: String, subtitle: String? = nil, icon: String? = nil, iconTint: Color = PlainpostTokens.Palette.accent) {
        self.init(title, subtitle: subtitle, icon: icon, iconTint: iconTint) { EmptyView() }
    }
}

/// A read-only value: the label leading, the value trailing in secondary text ("Status ·
/// Sorting 120 of 300", "Apple Intelligence · Ready").
struct FormValueRow: View {
    let title: String
    var subtitle: String?
    let value: String

    init(_ title: String, subtitle: String? = nil, value: String) {
        self.title = title
        self.subtitle = subtitle
        self.value = value
    }

    var body: some View {
        FormRow(title, subtitle: subtitle) {
            Text(value)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .multilineTextAlignment(.trailing)
        }
        .accessibilityElement(children: .combine)
    }
}

/// A row that leads somewhere: a page pushed in the settings stack (a chevron row on the Mac,
/// the system's navigation row on the iPhone), an action that opens something outside the form
/// (`action:`), or a web page (`url:`, the accent title with an arrow out).
struct FormLink<Destination: View>: View {
    private enum Target {
        case push(() -> Destination)
        case action(() -> Void)
        case url(URL)
    }

    let title: String
    var subtitle: String?
    var icon: String?
    var value: String?
    /// A custom leading mark in place of `icon` (`FormLink(_:subtitle:value:mark:destination:)`).
    private var mark: AnyView?
    private let target: Target
    /// A label of the caller's own in place of the title row (a device with its tag and status).
    private var customLabel: AnyView?
    @Environment(\.openURL) private var openURL

    init(
        _ title: String, subtitle: String? = nil, icon: String? = nil, value: String? = nil,
        @ViewBuilder destination: @escaping () -> Destination
    ) {
        self.title = title
        self.subtitle = subtitle
        self.icon = icon
        self.value = value
        target = .push(destination)
    }

    /// A pushed page whose row leads with a custom mark (a provider's brand mark) sized `side`
    /// (`FormMetrics.rowIconSide`), in place of an SF Symbol tile.
    init<Mark: View>(
        _ title: String, subtitle: String? = nil, value: String? = nil, @ViewBuilder mark: (CGFloat) -> Mark,
        @ViewBuilder destination: @escaping () -> Destination
    ) {
        self.title = title
        self.subtitle = subtitle
        self.value = value
        self.mark = AnyView(mark(FormMetrics.rowIconSide()))
        target = .push(destination)
    }

    private init(_ title: String, subtitle: String?, icon: String?, value: String?, target: Target) {
        self.title = title
        self.subtitle = subtitle
        self.icon = icon
        self.value = value
        self.target = target
    }

    var body: some View {
        switch target {
        case let .push(destination):
            #if os(macOS)
            // The Plainpost form draws no list cells, so a bare `NavigationLink` would be a push button.
            NavigationLink(destination: destination) { chevronRow }
                .buttonStyle(.plain)
            #else
            NavigationLink(destination: destination) { valueRow }
            #endif
        case let .action(action):
            Button(action: action) { chevronRow }
                .buttonStyle(.plain)
        case let .url(url):
            Button { openURL(url) } label: {
                HStack(spacing: PlainpostTokens.Spacing.s) {
                    Text(title).foregroundStyle(PlainpostTokens.Palette.accent)
                    Spacer(minLength: 0)
                    Image(systemName: "arrow.up.right")
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs, weight: .semibold))
                        .foregroundStyle(PlainpostTokens.Palette.accent)
                        .accessibilityHidden(true)
                }
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityAddTraits(.isLink)
        }
    }

    @ViewBuilder private var valueRow: some View {
        if let customLabel {
            customLabel
        } else {
            markedRow
        }
    }

    private var markedRow: some View {
        var row = FormRow(title, subtitle: subtitle, icon: icon) {
            if let value {
                Text(value).foregroundStyle(PlainpostTokens.Palette.secondaryText)
            }
        }
        row.mark = mark
        return row
    }

    private var chevronRow: some View {
        HStack(spacing: PlainpostTokens.Spacing.s) {
            valueRow
            Image(systemName: "chevron.forward")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs, weight: .semibold))
                .foregroundStyle(.tertiary)
                .accessibilityHidden(true)
        }
        .contentShape(Rectangle())
    }
}

extension FormLink where Destination == EmptyView {
    /// A row that runs `action` (opens a window, a sheet, the system's settings) with a chevron.
    init(_ title: String, subtitle: String? = nil, icon: String? = nil, value: String? = nil, action: @escaping () -> Void) {
        self.init(title, subtitle: subtitle, icon: icon, value: value, target: .action(action))
    }

    /// An action row that leads with a custom mark (a provider's brand mark) sized `side`.
    init<Mark: View>(
        _ title: String, subtitle: String? = nil, value: String? = nil, @ViewBuilder mark: (CGFloat) -> Mark,
        action: @escaping () -> Void
    ) {
        self.init(title, subtitle: subtitle, icon: nil, value: value, target: .action(action))
        self.mark = AnyView(mark(FormMetrics.rowIconSide()))
    }

    /// A row that opens a web page: the accent title and an arrow out.
    init(_ title: String, url: URL) {
        self.init(title, subtitle: nil, icon: nil, value: nil, target: .url(url))
    }

    /// A row that runs `action`, its label the caller's own (a `FormRow` with a tag or a coloured
    /// status), then the chevron. `title` names it for accessibility.
    init<Label: View>(_ title: String, action: @escaping () -> Void, @ViewBuilder label: () -> Label) {
        self.init(title, subtitle: nil, icon: nil, value: nil, target: .action(action))
        customLabel = AnyView(label())
    }
}

extension FormLink {
    /// A row that pushes `destination`, its label the caller's own.
    init<Label: View>(
        _ title: String, @ViewBuilder destination: @escaping () -> Destination, @ViewBuilder label: () -> Label
    ) {
        self.init(title, destination: destination)
        customLabel = AnyView(label())
    }
}

/// A status line (a check's result, a save's error, work in progress): the kind's glyph (a
/// spinner while working) and the words in the kind's colour. A row of its own in a section,
/// or a line in a footer or beside a row's buttons.
struct FormStatus: View {
    let kind: FormStatusKind
    let text: String

    init(_ kind: FormStatusKind, _ text: String) {
        self.kind = kind
        self.text = text
    }

    var body: some View {
        HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.s) {
            if let glyph = kind.systemImage {
                Image(systemName: glyph)
                    .foregroundStyle(kind.color)
                    .accessibilityHidden(true)
            } else {
                ProgressView()
                    .controlSize(.small)
                    .alignmentGuide(.firstTextBaseline) { $0[VerticalAlignment.center] + 4 }
                    .accessibilityHidden(true)
            }
            Text(text)
                .foregroundStyle(kind.color)
                .fixedSize(horizontal: false, vertical: true)
        }
        .font(PlainpostTokens.Typography.callout)
        .accessibilityElement(children: .combine)
    }
}

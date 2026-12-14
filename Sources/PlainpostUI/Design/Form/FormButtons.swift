import SwiftUI

/// A form button (`FormButtonLook`). In a row: Mac, a macOS glass button trailing in the row
/// (primary the accent prominent glass, destructive red); iPhone, a native accent text row (red
/// when destructive) the full width of the cell. `isWorking` shows a spinner and holds the
/// button off until the work ends. Title Case: "Check Connection".
struct FormButton: View {
    let title: String
    var role: FormButtonRole
    var systemImage: String?
    var isWorking: Bool
    var identifier: String?
    let action: () -> Void
    @Environment(\.formActionSubtitle) private var subtitle
    @Environment(\.isEnabled) private var isEnabled

    init(
        _ title: String, role: FormButtonRole = .secondary, systemImage: String? = nil, isWorking: Bool = false,
        identifier: String? = nil, action: @escaping () -> Void
    ) {
        self.title = title
        self.role = role
        self.systemImage = systemImage
        self.isWorking = isWorking
        self.identifier = identifier
        self.action = action
    }

    var body: some View {
        let look = FormButtonLook.look(role: role, placement: .row, isEnabled: isEnabled && !isWorking)
        #if os(macOS)
        FormGlassButton(look: look, role: role, action: action) {
            HStack(spacing: PlainpostTokens.Spacing.xs) {
                if isWorking {
                    ProgressView().controlSize(.mini)
                } else if let systemImage {
                    Image(systemName: systemImage).accessibilityHidden(true)
                }
                Text(title)
            }
        }
        .controlSize(.regular)
        .disabled(isWorking)
        .accessibilityIdentifier(identifier ?? "")
        #else
        Button(role: role == .destructive ? .destructive : nil, action: action) {
            HStack(spacing: PlainpostTokens.Spacing.s) {
                if let systemImage {
                    Image(systemName: systemImage).accessibilityHidden(true)
                }
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                    Text(title).fontWeight(look.weight)
                    if let subtitle, !subtitle.isEmpty {
                        Text(subtitle)
                            .font(PlainpostTokens.Typography.caption)
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                }
                Spacer(minLength: 0)
                if isWorking { ProgressView() }
            }
            .foregroundStyle(look.label)
            .contentShape(Rectangle())
        }
        .disabled(isWorking)
        .accessibilityIdentifier(identifier ?? "")
        #endif
    }
}

#if os(macOS)
/// The Mac's glass face for a look: prominent (filled with the tint) or plain glass.
private struct FormGlassButton<Label: View>: View {
    let look: FormButtonLook
    let role: FormButtonRole
    let action: () -> Void
    @ViewBuilder var label: Label
    @Environment(\.formGlassDrawsFlat) private var drawsFlat

    var body: some View {
        let button = Button(role: role == .destructive ? .destructive : nil, action: action) {
            label.foregroundStyle(look.label)
        }
        switch (look.surface, drawsFlat) {
        case (.prominentGlass, false):
            button.buttonStyle(.glassProminent).tint(look.tint)
        case (.prominentGlass, true):
            button.buttonStyle(.borderedProminent).tint(look.tint)
        case (.glass, false):
            button.buttonStyle(.glass).tint(look.tint)
        case (.glass, true):
            button.buttonStyle(.bordered).tint(look.tint)
        case (.text, _):
            button.buttonStyle(.plain)
        }
    }
}
#endif

/// A row of actions. Mac: System Settings' row: `leading` (a title and subtitle, or a status)
/// on the left, the buttons trailing side by side, the primary last; where they don't fit, the
/// buttons go under the leading, trailing. iPhone: every button is a text row of its own, the
/// primary first; a custom `leading` (a status) is a row above them, while a title-only leading
/// is the Mac's label alone (the buttons' words carry it) and its subtitle shows under the
/// primary button.
struct FormActionRow<Leading: View, Secondary: View, Primary: View>: View {
    private let leading: Leading
    private let secondary: Secondary
    private let primary: Primary
    private var leadingOnPhone = true
    private var inlineOnPhone = false
    private var phoneSubtitle: String?

    init(
        @ViewBuilder leading: () -> Leading, @ViewBuilder secondary: () -> Secondary,
        @ViewBuilder primary: () -> Primary
    ) {
        self.leading = leading()
        self.secondary = secondary()
        self.primary = primary()
    }

    private var hasLeading: Bool { Leading.self != EmptyView.self }

    var body: some View {
        #if os(macOS)
        ViewThatFits(in: .horizontal) {
            HStack(alignment: .center, spacing: FormMetrics.rowSpacing) {
                leadingSlot.layoutPriority(1)
                buttons.fixedSize()
            }
            VStack(alignment: .trailing, spacing: PlainpostTokens.Spacing.s) {
                leadingSlot
                buttons
            }
        }
        #else
        if inlineOnPhone {
            // An item and its one action (Add) in one row: the label leading, the action's
            // words trailing, as wide as they are.
            HStack(spacing: FormMetrics.rowSpacing) {
                leading.layoutPriority(1)
                Spacer(minLength: 0)
                primary.fixedSize()
            }
        } else {
        Group {
            if hasLeading, leadingOnPhone { leading }
            primary.environment(\.formActionSubtitle, phoneSubtitle)
            secondary
        }
        }
        #endif
    }

    #if os(macOS)
    /// The leading view, then the room that pushes the buttons to the trailing edge, even when
    /// the leading view draws nothing (a status that isn't there yet).
    private var leadingSlot: some View {
        HStack(spacing: 0) {
            leading
            Spacer(minLength: 0)
        }
    }

    private var buttons: some View {
        HStack(spacing: FormMetrics.buttonSpacing) {
            secondary
            primary
        }
    }
    #endif
}

extension FormActionRow where Leading == EmptyView {
    /// The buttons alone, trailing on the Mac.
    init(@ViewBuilder secondary: () -> Secondary, @ViewBuilder primary: () -> Primary) {
        self.init(leading: { EmptyView() }, secondary: secondary, primary: primary)
    }
}

extension FormActionRow where Leading == EmptyView, Secondary == EmptyView {
    init(@ViewBuilder primary: () -> Primary) {
        self.init(leading: { EmptyView() }, secondary: { EmptyView() }, primary: primary)
    }
}

extension FormActionRow where Leading == FormRowLabel {
    /// A described action, System Settings style: "Re-sort all mail · Large mailboxes may take
    /// hours" and its button. On the iPhone the subtitle shows under the primary button.
    init(
        _ title: String, subtitle: String? = nil, @ViewBuilder secondary: () -> Secondary,
        @ViewBuilder primary: () -> Primary
    ) {
        self.init(leading: { FormRowLabel(title, subtitle: subtitle) }, secondary: secondary, primary: primary)
        leadingOnPhone = false
        phoneSubtitle = subtitle
    }
}

extension FormActionRow where Leading == FormRowLabel, Secondary == EmptyView {
    /// An item of a list and its one action ("Receipts · Add"): on both apps the item's name
    /// leading and the action trailing in one row (the iPhone's accent words, not a row of their
    /// own), where the action's words alone wouldn't say what it acts on.
    init(item title: String, subtitle: String? = nil, @ViewBuilder primary: () -> Primary) {
        self.init(leading: { FormRowLabel(title, subtitle: subtitle) }, secondary: { EmptyView() }, primary: primary)
        inlineOnPhone = true
    }

    init(_ title: String, subtitle: String? = nil, @ViewBuilder primary: () -> Primary) {
        self.init(title, subtitle: subtitle, secondary: { EmptyView() }, primary: primary)
    }
}

extension EnvironmentValues {
    /// Draws the kit's glass buttons as bordered ones: for off-screen snapshots only, which can't
    /// draw Liquid Glass (a card holding two glass buttons came out blank). Never set in the apps.
    @Entry var formGlassDrawsFlat = false

    /// A `FormActionRow`'s subtitle, which its iPhone primary button shows under its title.
    @Entry var formActionSubtitle: String? = nil
}

/// A page's or a sheet's one main action, outside any list (onboarding's Continue, a sheet's
/// Save): the accent prominent glass on both apps, the full width on the iPhone. `size` is
/// large for a page's action; a card's own choices (a notice's Attach · Send Anyway) take regular.
struct FormPrimaryAction: View {
    let title: String
    var role: FormButtonRole
    var systemImage: String?
    var isWorking: Bool
    var size: ControlSize
    var identifier: String?
    let action: () -> Void

    init(
        _ title: String, role: FormButtonRole = .primary, systemImage: String? = nil, isWorking: Bool = false,
        size: ControlSize = .large, identifier: String? = nil, action: @escaping () -> Void
    ) {
        self.title = title
        self.role = role
        self.systemImage = systemImage
        self.isWorking = isWorking
        self.size = size
        self.identifier = identifier
        self.action = action
    }

    var body: some View {
        let look = FormButtonLook.look(role: role, placement: .standalone)
        Button(role: role == .destructive ? .destructive : nil, action: action) {
            FormStandaloneLabel(title: title, systemImage: systemImage, isWorking: isWorking, look: look)
        }
        .modifier(FormStandaloneSurface(look: look, size: size))
        .disabled(isWorking)
        .accessibilityIdentifier(identifier ?? "")
    }
}

/// A standalone Share… beside a flow's other actions (Add a Device's link): the system share
/// sheet behind `FormPrimaryAction`'s face, secondary unless told otherwise.
struct FormShareAction: View {
    let title: String
    let item: URL
    var role: FormButtonRole
    var identifier: String?

    init(_ title: String = "Share…", item: URL, role: FormButtonRole = .secondary, identifier: String? = nil) {
        self.title = title
        self.item = item
        self.role = role
        self.identifier = identifier
    }

    var body: some View {
        let look = FormButtonLook.look(role: role, placement: .standalone)
        ShareLink(item: item) {
            FormStandaloneLabel(title: title, systemImage: "square.and.arrow.up", isWorking: false, look: look)
        }
        .modifier(FormStandaloneSurface(look: look))
        .accessibilityIdentifier(identifier ?? "")
    }
}

/// A standalone action's words (and glyph, or the spinner while it works): the full width on the iPhone.
private struct FormStandaloneLabel: View {
    let title: String
    let systemImage: String?
    let isWorking: Bool
    let look: FormButtonLook

    var body: some View {
        HStack(spacing: PlainpostTokens.Spacing.s) {
            if isWorking {
                ProgressView().controlSize(.small).tint(look.label)
            } else if let systemImage {
                Image(systemName: systemImage).accessibilityHidden(true)
            }
            Text(title).fontWeight(look.weight)
        }
        .foregroundStyle(look.label)
        #if os(iOS)
        .frame(maxWidth: .infinity)
        #endif
    }
}

/// A standalone action's surface: the look's glass, large unless told otherwise (bordered in
/// off-screen snapshots).
private struct FormStandaloneSurface: ViewModifier {
    let look: FormButtonLook
    var size: ControlSize = .large
    @Environment(\.formGlassDrawsFlat) private var drawsFlat

    func body(content: Content) -> some View {
        Group {
            switch (look.surface, drawsFlat) {
            case (.prominentGlass, false): content.buttonStyle(.glassProminent).tint(look.tint)
            case (.prominentGlass, true): content.buttonStyle(.borderedProminent).tint(look.tint)
            case (.glass, false): content.buttonStyle(.glass)
            case (.glass, true): content.buttonStyle(.bordered)
            case (.text, _): content.buttonStyle(.plain)
            }
        }
        .controlSize(size)
    }
}

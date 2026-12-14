import SwiftUI

// The kit's menus and custom row marks: a row's "⋯" (`FormMoreMenu`), a button that offers a
// list of choices (`FormMenuButton`), and a row that leads with a mark of its own (a provider's
// brand mark) in place of an SF Symbol tile.

extension FormMetrics {
    /// A row's leading icon tile: the Mac's small tile, the iPhone's regular one (as `FormRow`'s
    /// `icon` draws it).
    public static func rowIconSize(_ platform: FormPlatform = .current) -> IconTileSize {
        platform == .mac ? .small : .regular
    }

    /// The side a custom row mark is drawn at, so it lines up with the icon tiles.
    public static func rowIconSide(_ platform: FormPlatform = .current) -> CGFloat {
        rowIconSize(platform).side
    }

    /// The least tap target of the iPhone's "⋯" (the Mac's is the glyph alone).
    public static func moreMenuMinSide(_ platform: FormPlatform = .current) -> CGFloat? {
        platform == .phone ? 44 : nil
    }
}

extension FormRow {
    /// A row that leads with a custom mark (a provider's brand mark) drawn at `side`
    /// (`FormMetrics.rowIconSide`), in place of an SF Symbol tile.
    init<Mark: View>(
        _ title: String, subtitle: String? = nil, @ViewBuilder mark: (CGFloat) -> Mark,
        @ViewBuilder trailing: () -> Trailing
    ) {
        self.init(title, subtitle: subtitle, trailing: trailing)
        self.mark = AnyView(mark(FormMetrics.rowIconSide()))
    }
}

extension FormRow where Trailing == EmptyView {
    init<Mark: View>(_ title: String, subtitle: String? = nil, @ViewBuilder mark: (CGFloat) -> Mark) {
        self.init(title, subtitle: subtitle, mark: mark) { EmptyView() }
    }
}

/// A row's "⋯": what else the row can do (Edit, Move Up, Move Down, Remove) in one quiet menu
/// at its trailing edge, the same on both apps. Mac: the secondary ellipsis, no chrome; iPhone:
/// the accent ellipsis circle with a 44 pt target. Its label names the row ("Work Options").
struct FormMoreMenu<Content: View>: View {
    let label: String
    var help: String?
    var identifier: String?
    @ViewBuilder var content: Content

    init(_ label: String, help: String? = nil, identifier: String? = nil, @ViewBuilder content: () -> Content) {
        self.label = label
        self.help = help
        self.identifier = identifier
        self.content = content()
    }

    var body: some View {
        let side = FormMetrics.moreMenuMinSide()
        Menu { content } label: {
            Image(systemName: FormPlatform.current == .mac ? "ellipsis" : "ellipsis.circle")
                .foregroundStyle(FormPlatform.current == .mac ? PlainpostTokens.Palette.secondaryText : PlainpostTokens.Palette.accent)
                .frame(minWidth: side, minHeight: side)
                .contentShape(Rectangle())
        }
        .menuStyle(.button)
        // Its own hit area: a tap elsewhere in the row never opens it.
        .buttonStyle(.borderless)
        .menuIndicator(.hidden)
        // The borderless menu tints its label: secondary on the Mac, the accent on the iPhone.
        .tint(FormPlatform.current == .mac ? PlainpostTokens.Palette.secondaryText : PlainpostTokens.Palette.accent)
        .fixedSize()
        .help(help ?? label)
        .accessibilityLabel(label)
        .accessibilityIdentifier(identifier ?? "")
    }
}

/// One choice of a `FormMenuButton`.
struct FormMenuChoice: Identifiable {
    let id: String
    let title: String
    var systemImage: String?
    let action: () -> Void

    init(id: String, _ title: String, systemImage: String? = nil, action: @escaping () -> Void) {
        self.id = id
        self.title = title
        self.systemImage = systemImage
        self.action = action
    }
}

/// A form button that offers a list of choices ("Add Action…"): Mac, a `FormButton`-faced pop-up
/// menu (a small glass button, trailing); iPhone, an accent text row that opens the choices as a
/// dialog (a menu in an editing list doesn't open). `dialogTitle` heads the iPhone's dialog.
struct FormMenuButton: View {
    let title: String
    var systemImage: String?
    var dialogTitle: String?
    let choices: [FormMenuChoice]
    var identifier: String?
    @State private var isChoosing = false
    @Environment(\.isEnabled) private var isEnabled
    #if os(macOS)
    @Environment(\.formGlassDrawsFlat) private var drawsFlat
    #endif

    init(
        _ title: String, systemImage: String? = nil, dialogTitle: String? = nil, choices: [FormMenuChoice],
        identifier: String? = nil
    ) {
        self.title = title
        self.systemImage = systemImage
        self.dialogTitle = dialogTitle
        self.choices = choices
        self.identifier = identifier
    }

    var body: some View {
        #if os(macOS)
        let look = FormButtonLook.look(role: .secondary, placement: .row, isEnabled: isEnabled)
        let menu = Menu {
            ForEach(choices) { choice in
                if let image = choice.systemImage {
                    Button(choice.title, systemImage: image, action: choice.action)
                } else {
                    Button(choice.title, action: choice.action)
                }
            }
        } label: {
            HStack(spacing: PlainpostTokens.Spacing.xs) {
                if let systemImage { Image(systemName: systemImage).accessibilityHidden(true) }
                Text(title)
            }
            .foregroundStyle(look.label)
        }
        .menuStyle(.button)
        .menuIndicator(.hidden)
        .controlSize(.regular)
        .fixedSize()
        .accessibilityIdentifier(identifier ?? "")
        if drawsFlat {
            menu.buttonStyle(.bordered).tint(look.tint)
        } else {
            menu.buttonStyle(.glass).tint(look.tint)
        }
        #else
        FormButton(title, systemImage: systemImage, identifier: identifier) { isChoosing = true }
            .confirmationDialog(dialogTitle ?? title, isPresented: $isChoosing, titleVisibility: .visible) {
                ForEach(choices) { choice in
                    Button(choice.title, action: choice.action)
                }
            }
        #endif
    }
}

/// A form button that shares `item` (the system's share sheet or menu): `FormButton`'s face on
/// both apps (Mac: a small glass button, trailing; iPhone: an accent text row).
struct FormShareButton<Item: Transferable>: View {
    let title: String
    let item: Item
    let preview: SharePreview<Never, Never>
    var identifier: String?
    @Environment(\.isEnabled) private var isEnabled
    #if os(macOS)
    @Environment(\.formGlassDrawsFlat) private var drawsFlat
    #endif

    init(_ title: String, item: Item, preview: SharePreview<Never, Never>, identifier: String? = nil) {
        self.title = title
        self.item = item
        self.preview = preview
        self.identifier = identifier
    }

    var body: some View {
        let look = FormButtonLook.look(role: .secondary, placement: .row, isEnabled: isEnabled)
        #if os(macOS)
        let link = ShareLink(item: item, preview: preview) {
            Text(title).foregroundStyle(look.label)
        }
        .controlSize(.regular)
        .fixedSize()
        .accessibilityIdentifier(identifier ?? "")
        if drawsFlat {
            link.buttonStyle(.bordered).tint(look.tint)
        } else {
            link.buttonStyle(.glass).tint(look.tint)
        }
        #else
        ShareLink(item: item, preview: preview) {
            HStack {
                Text(title).fontWeight(look.weight)
                Spacer(minLength: 0)
            }
            .foregroundStyle(look.label)
            .contentShape(Rectangle())
        }
        .accessibilityIdentifier(identifier ?? "")
        #endif
    }
}

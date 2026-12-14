import SwiftUI
import PlainpostCore
import PlainpostNotificationAvatar
import PlainpostOperations
#if os(macOS)
import AppKit
#elseif canImport(UIKit)
import UIKit
#endif

#if os(iOS)
private let localDeviceName = "device"
private let localKeychainName = "Keychain on this device"
#else
private let localDeviceName = "Mac"
private let localKeychainName = "macOS Keychain"
#endif

/// ⌘K: the field first, then the commands as flat rows grouped under quiet titles. ↑↓ move the
/// one selected row, Return runs it, Esc or a click outside closes.
struct CommandCenterPanel: View {
    @ObservedObject var viewModel: CommandCenterViewModel
    let onExecute: (CommandCenterCommand) -> Void
    @FocusState private var searchFocused: Bool

    init(
        viewModel: CommandCenterViewModel,
        onExecute: @escaping (CommandCenterCommand) -> Void = { _ in }
    ) {
        self.viewModel = viewModel
        self.onExecute = onExecute
    }

    /// The most the list takes: about 10 rows with their group titles. It shows whole rows
    /// only (`PlainpostPaletteMetrics.listHeight`), so it is often a little shorter.
    static let listHeight: CGFloat = 404
    static let width: CGFloat = 600
    /// The list's height while nothing matches: room for the one quiet line.
    static let emptyListHeight: CGFloat = 96
    /// The footer's key hints, as the window's hint strip shows its own.
    static let footerHints: [PlainpostPaletteHint] = [
        PlainpostPaletteHint(key: "↩", title: "Run"), .select, .close,
    ]

    /// The list's height for `sections`: whole rows up to `listHeight`.
    static func listHeight(for sections: [CommandCenterSection]) -> CGFloat {
        let items = CommandCenterSection.listItems(sections)
        guard items.contains(.row) else { return emptyListHeight }
        return PlainpostPaletteMetrics.listHeight(for: items, maxHeight: listHeight)
    }

    private var searchPrompt: String {
        #if os(iOS)
        "Search commands"
        #else
        "Search mail, folders, settings, or commands"
        #endif
    }

    var body: some View {
        PlainpostPaletteSurface(width: Self.width) {
            VStack(spacing: 0) {
                SearchField(
                    searchPrompt,
                    text: $viewModel.query,
                    isFocused: $searchFocused,
                    accessibilityIdentifier: "command-center.search",
                    onSubmit: submitSelectedCommand
                )
                results
                    #if os(iOS)
                    .frame(maxHeight: 240)
                    #else
                    .frame(height: Self.listHeight(for: viewModel.sections))
                    #endif
                #if os(macOS)
                PlainpostPaletteCaption(text: "", hints: Self.footerHints)
                #endif
            }
        }
        #if os(iOS)
        .padding(.horizontal, 16)
        #else
        // The field stays put while the list grows and shrinks with the matches: the panel
        // hangs from the top of a frame its tallest list fills.
        .frame(height: PlainpostPaletteMetrics.fieldHeight + Self.listHeight + PlainpostPaletteCaption.height,
               alignment: .top)
        #endif
        .paletteKeys { key in
            switch key {
            case .up: viewModel.moveSelection(.up)
            case .down: viewModel.moveSelection(.down)
            case .submit: submitSelectedCommand()
            case .close: viewModel.close()
            }
            return true
        }
        #if os(iOS)
        .onKeyPress(.upArrow) {
            viewModel.moveSelection(.up)
            return .handled
        }
        .onKeyPress(.downArrow) {
            viewModel.moveSelection(.down)
            return .handled
        }
        #endif
        .onKeyPress(.escape) {
            viewModel.close()
            return .handled
        }
        #if os(macOS)
        .onExitCommand(perform: viewModel.close)
        .focusSection()
        #endif
        .accessibilityElement(children: .contain)
        .accessibilityAddTraits(.isModal)
        .accessibilityLabel(Text("Command Center"))
        .onAppear {
            DispatchQueue.main.async { searchFocused = true }
        }
    }

    @ViewBuilder
    private var results: some View {
        if viewModel.filteredCommands.isEmpty {
            PlainpostPaletteEmpty(title: "No matching commands")
        } else {
            ScrollViewReader { proxy in
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 0) {
                        ForEach(viewModel.sections) { section in
                            if !section.commands.isEmpty {
                                PlainpostPaletteSectionHeader(title: section.title)
                                ForEach(section.commands) { command in
                                    CommandCenterRow(
                                        command: command,
                                        subtitle: section.subtitle(for: command),
                                        highlighted: command.id == viewModel.selectedCommandID
                                    ) {
                                        execute(command)
                                    }
                                    .id(command.id)
                                }
                            }
                        }
                    }
                    // Every list here opens with a group title.
                    .padding(PlainpostPaletteMetrics.listPadding(startsWithHeader: true))
                }
                .onChange(of: viewModel.selectedCommandID) { _, id in
                    guard let id else { return }
                    proxy.scrollTo(id)
                }
            }
        }
    }

    private func submitSelectedCommand() {
        guard let command = try? viewModel.submitSelected() else {
            return
        }
        onExecute(command)
    }

    private func execute(_ command: CommandCenterCommand) {
        do {
            viewModel.select(commandID: command.id)
            try viewModel.execute(commandID: command.id)
            onExecute(command)
        } catch {
            // Only commands supplied by the view model are rendered.
        }
    }
}

/// One ⌘K command: its glyph, title, the group where the section doesn't name it, and its
/// shortcut (↩ on the selected row when it has none).
struct CommandCenterRow: View {
    let command: CommandCenterCommand
    let subtitle: String?
    let highlighted: Bool
    let action: () -> Void

    init(
        command: CommandCenterCommand, subtitle: String? = nil, highlighted: Bool = false,
        action: @escaping () -> Void
    ) {
        self.command = command
        self.subtitle = subtitle
        self.highlighted = highlighted
        self.action = action
    }

    var body: some View {
        Button(action: action) {
            PlainpostRow(
                systemImage: command.systemImage, title: command.title, subtitle: subtitle, style: .palette, isSelected: highlighted
            ) {
                #if os(macOS)
                if let shortcut = command.keyboardShortcut {
                    Keycap(shortcut, on: .overlay)
                } else if highlighted {
                    Keycap("↩", on: .overlay)
                }
                #endif
            }
        }
        .buttonStyle(.plain)
        .accessibilityValue(highlighted ? "Selected" : "Not selected")
        .accessibilityIdentifier("command-center.\(command.id)")
        .accessibilityAddTraits(highlighted ? .isSelected : [])
    }
}

#if os(macOS)
struct MacNotificationEnablementCallout: View {
    @ObservedObject var model: NotificationPermissionModel

    /// An inline strip under the list header, like the list's other notices: it pushes the
    /// rows down rather than floating over the tabs.
    var body: some View {
        PlainpostNotice(
            .info,
            title: "Enable new-mail notifications",
            message: "Plainpost asks for permission only if you choose Enable.",
            systemImage: "bell.badge",
            style: .strip,
            actionsPlacement: .trailing
        ) {
            Button("Not Now") { model.dismissCallout() }
                .buttonStyle(.plainpost(.quiet, size: .small))
            Button("Enable") { Task { await model.enable() } }
                .buttonStyle(.plainpost(.primary, size: .small))
        }
        .accessibilityIdentifier("mailbox.notificationCallout")
    }
}
#endif

public enum PlainpostPrivacyPreference {
    public static let blockRemoteImagesKey = "Plainpost.privacy.blockRemoteImages"

    public static var blockRemoteImagesEnabled: Bool {
        let defaults = UserDefaults.standard
        guard defaults.object(forKey: blockRemoteImagesKey) != nil else {
            return true
        }
        return defaults.bool(forKey: blockRemoteImagesKey)
    }
}

/// A local-only identity treatment for message senders. It deliberately never
/// resolves Gravatar, favicons, or other remote identity sources. The identity itself
/// (initials, brand, hue) is `SenderMonogram`, shared with the notifications, which draw the
/// same monogram when a sender has no photo; this adds its SwiftUI colours.
struct MailSenderIdentity: Equatable, Sendable {
    typealias Brand = SenderMonogram.Brand

    let monogram: SenderMonogram
    var address: String { monogram.address }
    var displayName: String { monogram.displayName }
    var initials: String { monogram.initials }
    var brand: Brand { monogram.brand }
    var paletteIndex: Int { monogram.paletteIndex }

    init(sender: String, displayName: String? = nil) {
        monogram = SenderMonogram(sender: sender, displayName: displayName)
    }

    /// The sender's hue: by the whole address, else by the name (`SenderMonogram`).
    static func paletteIndex(address: String, displayName: String) -> Int {
        SenderMonogram.paletteIndex(address: address, displayName: displayName)
    }

    /// `SenderMonogram.palettes` as (lighter, deeper) colours.
    static let palettes: [(Color, Color)] = SenderMonogram.palettes.map {
        (Color(hex: UInt($0.light)), Color(hex: UInt($0.deep)))
    }

    /// The letters an avatar of `size` shows: two don't fit a small one ("NW" came out "N…"
    /// at 18 pt), so it shows the first.
    func avatarInitials(size: CGFloat) -> String {
        monogram.avatarInitials(size: Double(size))
    }

    /// The muted avatar's disc (`MailSenderAvatar.Style.muted`): on a dark list the brand or
    /// palette's lighter colour at 35%, on a light one its deeper colour at 80%, so the
    /// near-white letter on it reads in both (the old 20% disc with a tinted letter was ~2:1).
    func mutedFill(dark: Bool) -> Color {
        dark ? colors.0.opacity(MailSenderAvatar.Style.mutedFillOpacityDark)
            : colors.1.opacity(MailSenderAvatar.Style.mutedFillOpacityLight)
    }

    /// The tinted avatar's disc (`MailSenderAvatar.Style.tinted`): the deeper colour at 16% in
    /// light, the lighter at 26% in dark.
    func tintFill(dark: Bool) -> Color {
        dark ? colors.0.opacity(MailSenderAvatar.Style.tintFillOpacityDark)
            : colors.1.opacity(MailSenderAvatar.Style.tintFillOpacityLight)
    }

    /// The tinted avatar's letter: the deeper colour in light, the lighter in dark.
    func tintGlyph(dark: Bool) -> Color { dark ? colors.0 : colors.1 }

    var colors: (Color, Color) {
        let colors = monogram.colors
        return (Color(hex: UInt(colors.light)), Color(hex: UInt(colors.deep)))
    }
}

struct MailSenderAvatar: View {
    /// How the avatar without a picture looks: a solid gradient disc with white initials, or
    /// (the Mac list's rows, search, the reader) a quieter disc of the sender's hue with one
    /// near-white letter in it (`MailSenderIdentity.mutedFill`).
    enum Style: Equatable, Sendable {
        case solid
        case muted
        /// The reader cards' name for `muted`: the same treatment.
        case legible
        /// A large avatar that must not shout (the Mac contact column's 40 pt one): a light tint
        /// of the sender's hue with the letter in that hue (`MailSenderIdentity.tintFill`,
        /// `tintGlyph`), not a saturated disc (r6 panel: the 56 pt red disc was the loudest
        /// thing on screen).
        case tinted

        /// The tinted disc's opacity of the sender's hue, per appearance.
        static let tintFillOpacityLight: Double = 0.16
        static let tintFillOpacityDark: Double = 0.26

        /// The muted disc's opacity of the sender's hue, per appearance.
        static let mutedFillOpacityDark: Double = 0.35
        static let mutedFillOpacityLight: Double = 0.8

        /// The muted letter (or brand glyph): #E8E8E8 on a dark list, white on a light one.
        static func mutedGlyph(dark: Bool) -> Color {
            dark ? Color(.sRGB, red: 0xE8 / 255, green: 0xE8 / 255, blue: 0xE8 / 255) : .white
        }

        /// The muted letter's (or brand glyph's) point size in an avatar of `size`: 11 pt in
        /// the list's 24 pt avatar.
        static func mutedGlyphSize(for size: CGFloat) -> CGFloat {
            max(9, (size * 0.46).rounded())
        }
    }

    @AppStorage(SiteIconPreference.fetchEnabledKey) private var fetchSiteIcons = true
    @Environment(\.mailContactDirectorySnapshot) private var contactDirectory
    @Environment(\.mailSiteIconDirectory) private var siteIconDirectory
    private let identity: MailSenderIdentity
    let size: CGFloat
    var style: Style = .solid

    init(sender: String, displayName: String? = nil, size: CGFloat, style: Style = .solid) {
        identity = MailSenderIdentity(sender: sender, displayName: displayName)
        self.size = size
        self.style = style
    }

    init(identity: MailSenderIdentity, size: CGFloat, style: Style = .solid) {
        self.identity = identity
        self.size = size
        self.style = style
    }

    var body: some View {
        Group {
            if let contact = contactDirectory.contact(for: identity.address),
               contact.thumbnailImageData != nil {
                MailContactPhoto(contact: contact, size: size)
            } else if let siteIconDirectory {
                ObservedSiteIconAvatar(directory: siteIconDirectory, identity: identity, size: size, style: style)
            } else {
                SenderAvatarFallback(identity: identity, size: size, style: style)
            }
        }
        .task(id: fetchSiteIcons) {
            guard contactDirectory.contact(for: identity.address)?.thumbnailImageData == nil else { return }
            siteIconDirectory?.resolveIfNeeded(sender: identity.address)
        }
        .accessibilityLabel("\(identity.displayName), \(identity.address)")
    }
}

private struct ObservedSiteIconAvatar: View {
    @ObservedObject var directory: SiteIconDirectoryModel
    let identity: MailSenderIdentity
    let size: CGFloat
    let style: MailSenderAvatar.Style

    var body: some View {
        if let data = directory.data(for: identity.address) {
            SiteIconAvatar(data: data, size: size)
        } else {
            SenderAvatarFallback(identity: identity, size: size, style: style)
        }
    }
}

private struct SenderAvatarFallback: View {
    let identity: MailSenderIdentity
    let size: CGFloat
    var style: MailSenderAvatar.Style = .solid
    @Environment(\.colorScheme) private var colorScheme

    var body: some View {
        switch style {
        case .solid: solid
        case .muted: muted
        case .legible: legible
        case .tinted: tinted
        }
    }

    /// The sender's hue as a light tint, the letter (or brand glyph) in the hue itself.
    private var tinted: some View {
        let dark = colorScheme == .dark
        let glyphSize = MailSenderAvatar.Style.mutedGlyphSize(for: size)
        let glyph = identity.tintGlyph(dark: dark)
        return ZStack {
            Circle().fill(identity.tintFill(dark: dark))
            if let symbol = identity.brand.symbol {
                Image(systemName: symbol)
                    .font(PlainpostTokens.Typography.glyph(glyphSize, weight: .medium))
                    .foregroundStyle(glyph)
            } else {
                Text(String(identity.initials.prefix(1)))
                    .font(PlainpostTokens.Typography.glyph(glyphSize, weight: .medium))
                    .foregroundStyle(glyph)
            }
        }
        .frame(width: size, height: size)
    }

    /// `legible` is the reader's name for the list's muted style: one treatment everywhere.
    private var legible: some View { muted }

    /// The sender's hue, quieted, with one near-white letter (or brand glyph): identity that
    /// reads without a saturated dot in every row.
    private var muted: some View {
        let dark = colorScheme == .dark
        let glyphSize = MailSenderAvatar.Style.mutedGlyphSize(for: size)
        let glyph = MailSenderAvatar.Style.mutedGlyph(dark: dark)
        return ZStack {
            Circle().fill(identity.mutedFill(dark: dark))
            if let symbol = identity.brand.symbol {
                Image(systemName: symbol)
                    .font(PlainpostTokens.Typography.glyph(glyphSize, weight: .semibold))
                    .foregroundStyle(glyph)
            } else {
                Text(String(identity.initials.prefix(1)))
                    .font(PlainpostTokens.Typography.glyph(glyphSize, weight: .semibold))
                    .foregroundStyle(glyph)
            }
        }
        .frame(width: size, height: size)
    }

    private var solid: some View {
        ZStack {
            Circle().fill(LinearGradient(colors: [identity.colors.0, identity.colors.1], startPoint: .topLeading, endPoint: .bottomTrailing))
            if let symbol = identity.brand.symbol {
                Image(systemName: symbol)
                    .font(PlainpostTokens.Typography.glyph(max(11, size * 0.36), weight: .semibold))
                    .foregroundStyle(.white)
            } else {
                Text(identity.avatarInitials(size: size))
                    .font(PlainpostTokens.Typography.glyph(max(10, size * 0.32), weight: .bold))
                    .foregroundStyle(.white)
            }
        }
        .frame(width: size, height: size)
    }
}

private struct SiteIconAvatar: View {
    let data: Data
    let size: CGFloat

    var body: some View {
        Group {
#if canImport(AppKit)
            if let image = NSImage(data: data) {
                Image(nsImage: image).resizable().scaledToFill()
            }
#elseif canImport(UIKit)
            if let image = UIImage(data: data) {
                Image(uiImage: image).resizable().scaledToFill()
            }
#endif
        }
        .frame(width: size, height: size)
        .clipShape(Circle())
    }
}

public struct MailAccessibilityPreviewOverrides: Equatable, Sendable {
    public let increasedContrast: Bool?
    public let reduceTransparency: Bool?
    public let reduceMotion: Bool?
    public let hoveredMailboxRowID: String?
    public let hoveredReadStateMessageID: String?

    public init(
        increasedContrast: Bool? = nil,
        reduceTransparency: Bool? = nil,
        reduceMotion: Bool? = nil,
        hoveredMailboxRowID: String? = nil,
        hoveredReadStateMessageID: String? = nil
    ) {
        self.increasedContrast = increasedContrast
        self.reduceTransparency = reduceTransparency
        self.reduceMotion = reduceMotion
        self.hoveredMailboxRowID = hoveredMailboxRowID
        self.hoveredReadStateMessageID = hoveredReadStateMessageID
    }
}

private struct MailAccessibilityPreviewOverridesKey: EnvironmentKey {
    static let defaultValue = MailAccessibilityPreviewOverrides()
}

extension EnvironmentValues {
    var mailAccessibilityPreviewOverrides: MailAccessibilityPreviewOverrides {
        get { self[MailAccessibilityPreviewOverridesKey.self] }
        set { self[MailAccessibilityPreviewOverridesKey.self] = newValue }
    }
}

public extension View {
    func mailAccessibilityPreview(
        increasedContrast: Bool? = nil,
        reduceTransparency: Bool? = nil,
        reduceMotion: Bool? = nil,
        hoveredMailboxRowID: String? = nil,
        hoveredReadStateMessageID: String? = nil
    ) -> some View {
        environment(
            \.mailAccessibilityPreviewOverrides,
            MailAccessibilityPreviewOverrides(
                increasedContrast: increasedContrast,
                reduceTransparency: reduceTransparency,
                reduceMotion: reduceMotion,
                hoveredMailboxRowID: hoveredMailboxRowID,
                hoveredReadStateMessageID: hoveredReadStateMessageID
            )
        )
    }
}

extension View {
    @ViewBuilder
    func mailGlassButtonStyle() -> some View {
#if os(macOS)
        self.buttonStyle(.glass)
#else
        self.buttonStyle(.bordered)
#endif
    }

    @ViewBuilder
    func mailInspectorColumnWidth() -> some View {
#if os(macOS)
        self.inspectorColumnWidth(min: 300, ideal: 360, max: 460)
#else
        self
#endif
    }

    /// The glass level under `plainpostSurface(.glass)`.
    @ViewBuilder
    func liquidGlassPanel(cornerRadius: CGFloat = PlainpostTokens.Radius.sheet) -> some View {
#if os(macOS)
        modifier(MailLiquidGlassPanelModifier(cornerRadius: cornerRadius))
#else
        self.background(.regularMaterial, in: RoundedRectangle(cornerRadius: cornerRadius, style: .continuous))
#endif
    }
}

#if os(macOS)
private struct MailLiquidGlassPanelModifier: ViewModifier {
    let cornerRadius: CGFloat
    @Environment(\.accessibilityReduceTransparency) private var systemReduceTransparency
    @Environment(\.colorSchemeContrast) private var systemContrast
    @Environment(\.mailAccessibilityPreviewOverrides) private var previewOverrides

    private var reduceTransparency: Bool {
        previewOverrides.reduceTransparency ?? systemReduceTransparency
    }

    private var increasedContrast: Bool {
        previewOverrides.increasedContrast ?? (systemContrast == .increased)
    }

    @ViewBuilder
    func body(content: Content) -> some View {
        if reduceTransparency {
            content
                .background(
                    PlainpostTokens.Palette.elevatedFill,
                    in: RoundedRectangle(cornerRadius: cornerRadius, style: .continuous)
                )
                .overlay {
                    RoundedRectangle(cornerRadius: cornerRadius, style: .continuous)
                        .stroke(PlainpostTokens.Palette.strongHairline, lineWidth: increasedContrast ? 2 : 1)
                }
        } else {
            content
                .background(
                    .ultraThinMaterial,
                    in: RoundedRectangle(cornerRadius: cornerRadius, style: .continuous)
                )
                .glassEffect(.regular, in: .rect(cornerRadius: cornerRadius))
                .overlay {
                    if increasedContrast {
                        RoundedRectangle(cornerRadius: cornerRadius, style: .continuous)
                            .stroke(PlainpostTokens.Palette.primaryText.opacity(0.46), lineWidth: 2)
                    }
                }
        }
    }
}
#endif

struct MailCategoryBadge: View {
    let label: String
    @Environment(\.colorSchemeContrast) private var systemContrast
    @Environment(\.mailAccessibilityPreviewOverrides) private var previewOverrides

    private var increasedContrast: Bool {
        previewOverrides.increasedContrast ?? (systemContrast == .increased)
    }

    /// Every category is a neutral grey tag, People included: blue means "interactive" (the r5
    /// panel read the blue People chip as a link and the loudest thing above the fold).
    var body: some View {
        PlainpostChip(text: label, tint: nil, increasedContrast: increasedContrast)
        .accessibilityLabel("Category: \(label)")
    }
}

extension String {
    var mailDisplayName: String {
        MailSenderIdentity(sender: self).displayName
    }

    var mailInitials: String {
        MailSenderIdentity(sender: self).initials
    }
}

extension SmartCategory {
    var rowSymbol: String {
        switch self {
        case .personal:
            "person.2"
        case .notification:
            "bell"
        case .newsletter:
            "newspaper"
        case .receipt:
            "receipt"
        case .security:
            "lock.shield"
        case .finance:
            "creditcard"
        case .travel:
            "airplane"
        case .support:
            "questionmark.bubble"
        case .social:
            "person.2"
        case .system:
            "gearshape"
        case .invitation:
            "calendar"
        case .invitationResponse:
            "calendar.badge.checkmark"
        case .unknown:
            "tray"
        }
    }
}

extension Color {
    init(hex: UInt, opacity: Double = 1) {
        self.init(
            .sRGB,
            red: Double((hex >> 16) & 0xFF) / 255,
            green: Double((hex >> 8) & 0xFF) / 255,
            blue: Double(hex & 0xFF) / 255,
            opacity: opacity
        )
    }
}

#Preview {
    PlainpostRootView()
}

